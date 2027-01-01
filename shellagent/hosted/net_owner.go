package hosted

// Owner-configured network origins (capability net.ownerOrigins).
//
// server.net may name `configKeys`: `string` config fields without a
// default. The URL the machine owner stores in each becomes an allowed
// destination prefix for host.net.request and host.net.download, read again
// on every request. HTTPS owner URLs behave like connect entries. Plain
// http:// is accepted only when the owner URL names a private destination,
// and every dial made for an http request must reach a private address.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/amitbet/dynapp-agent/shellagent/connect"
)

// CapNetOwnerOrigins is the server.requires token for server.net configKeys.
const CapNetOwnerOrigins = "net.ownerOrigins"

// CapNetOriginList: an owner origin field may hold several URLs separated by
// whitespace or commas, and the entry "https://*", which allows any public
// https destination (never a private address).
const CapNetOriginList = "net.originList"

// CapNetRedirects: net.request takes redirect "manual" and answers repeated
// response headers in headerValues.
const CapNetRedirects = "net.redirects"

const (
	maxNetConfigKeys = 8
	maxOwnerOrigins  = 128 // per config key

	// anyPublicHTTPS is an owner entry, never a package connect entry.
	anyPublicHTTPS = "https://*"
)

// parseNetPermission validates `connect` and `configKeys`. Both belong to
// server.net only; it needs at least one of them.
func parseNetPermission(object map[string]any, p *Permission) error {
	connectValue := object["connect"]
	hasConnect := connectValue != nil
	keysValue, hasKeys := object["configKeys"]
	hasKeys = hasKeys && keysValue != nil
	if p.Permission != PermNet {
		if hasConnect {
			return errors.New("connect is allowed only on server.net")
		}
		if hasKeys {
			return errors.New("configKeys is allowed only on server.net")
		}
		return nil
	}
	if hasKeys {
		list, ok := keysValue.([]any)
		if !ok || len(list) == 0 || len(list) > maxNetConfigKeys {
			return fmt.Errorf("server.net configKeys must list 1 to %d config keys", maxNetConfigKeys)
		}
		for _, item := range list {
			key, _ := item.(string)
			if !configKeyPattern.MatchString(key) || slices.Contains(p.ConfigKeys, key) {
				return fmt.Errorf("server.net configKeys has an invalid or repeated key %q", key)
			}
			p.ConfigKeys = append(p.ConfigKeys, key)
		}
	}
	entries := connect.Entries(connectValue)
	if len(entries) == 0 && !hasKeys {
		return errors.New("server.net must list 1 to 32 https connect entries or name owner configKeys")
	}
	if len(entries) > 32 {
		return errors.New("server.net must list 1 to 32 https connect entries")
	}
	if len(entries) > 0 {
		if _, err := connect.Patterns(entries, "https"); err != nil {
			return fmt.Errorf("server.net connect: %v", err)
		}
		p.Connect = entries
	}
	return nil
}

// validateNetConfigKeys runs after server.config is parsed: each configKey
// must name a `string` field the package does not pre-fill.
func (s *Spec) validateNetConfigKeys() error {
	for _, key := range s.NetConfigKeys() {
		index := slices.IndexFunc(s.Config, func(field ConfigField) bool { return field.Key == key })
		if index < 0 {
			return fmt.Errorf("server.net configKeys names %s, which is not in server.config", key)
		}
		field := &s.Config[index]
		if field.Type != "string" {
			return fmt.Errorf("server.config %s must be a string to hold a server.net origin", key)
		}
		if text, _ := field.Default.(string); field.Default != nil && text != "" {
			return fmt.Errorf("server.config %s may not have a default; the machine owner sets it", key)
		}
		field.Default = nil
	}
	return nil
}

// NetConfigKeys lists the server.net owner-origin config keys.
func (s *Spec) NetConfigKeys() []string {
	if p := s.permission(PermNet); p != nil {
		return append([]string(nil), p.ConfigKeys...)
	}
	return nil
}

// coversNetConfigKeys reports whether next names no owner-origin key that
// old lacks (a new key is a new grant and pauses automatic updates).
func coversNetConfigKeys(old, next *Permission) bool {
	for _, key := range next.ConfigKeys {
		if !slices.Contains(old.ConfigKeys, key) {
			return false
		}
	}
	return true
}

// ---- runtime ----

// ownerNet is per-install state for owner origins. Safe for concurrent use.
type ownerNet struct {
	logged sync.Map // "key\x00value" -> struct{}: invalid values already logged

	once            sync.Once
	private, public http.RoundTripper

	// lookup resolves host names for guarded (http) dials; nil uses the
	// system resolver. Tests replace it.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

// netPatterns returns the connect patterns plus the owner origins
// currently configured. It reads the config on every call.
func (h *hostAPI) netPatterns() []string {
	patterns := h.spec.NetPatterns()
	keys := h.spec.NetConfigKeys()
	if len(keys) == 0 || h.config == nil {
		return patterns
	}
	values := h.config()
	for _, key := range keys {
		raw, _ := values[key].(string)
		list := splitOwnerOrigins(raw)
		if len(list) == 0 {
			h.ownerNetState().logOnce(h, key, "", errors.New("empty"))
		}
		if len(list) > maxOwnerOrigins {
			h.ownerNetState().logOnce(h, key, raw, fmt.Errorf("only the first %d addresses are used", maxOwnerOrigins))
			list = list[:maxOwnerOrigins]
		}
		for _, item := range list {
			pattern, err := ownerOriginPattern(item)
			if err != nil {
				h.ownerNetState().logOnce(h, key, item, err)
				continue
			}
			if !slices.Contains(patterns, pattern) {
				patterns = append(patterns, pattern)
			}
		}
	}
	return patterns
}

// splitOwnerOrigins separates the addresses in one owner field.
func splitOwnerOrigins(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

// netURLAllowed is connect.URLAllowed plus the owner's "https://*" entry.
func netURLAllowed(raw string, patterns []string) bool {
	return connect.URLAllowed(raw, patterns) || slices.Contains(patterns, anyPublicHTTPS) && publicHTTPSURL(raw)
}

// publicHTTPSURL accepts an https URL that does not name a private host. The
// dial check (publicDial) covers names that resolve to private addresses.
func publicHTTPSURL(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && parsed.Scheme == "https" && parsed.User == nil && parsed.Hostname() != "" && !privateHostName(parsed.Hostname())
}

func (h *hostAPI) ownerNetState() *ownerNet {
	if h.parent != nil {
		return h.parent.ownerNetState()
	}
	return &h.ownerNet
}

func (o *ownerNet) logOnce(h *hostAPI, key, value string, err error) {
	if _, seen := o.logged.LoadOrStore(key+"\x00"+value, struct{}{}); seen || h.log == nil {
		return
	}
	if strings.TrimSpace(value) == "" {
		h.log.Addf("info", "server.net owner origin %s is not set", key)
		return
	}
	h.log.Addf("warn", "server.net owner origin %s is ignored: %v", key, err)
}

// ownerOriginPattern normalizes one owner-configured URL into a connect
// pattern: any https URL, or an http URL naming a private destination.
func ownerOriginPattern(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("empty")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("not a URL")
	}
	if raw == anyPublicHTTPS || raw == anyPublicHTTPS+"/" {
		return anyPublicHTTPS, nil
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if !privateHostName(parsed.Hostname()) {
			return "", errors.New("plain http is allowed only for a private (LAN or loopback) destination")
		}
	default:
		return "", errors.New("must be an http or https URL")
	}
	patterns, err := connect.Patterns([]string{raw}, parsed.Scheme)
	if err != nil || len(patterns) != 1 {
		return "", errors.New("must be an origin or path prefix without credentials, query or wildcards")
	}
	return patterns[0], nil
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// privateAddr: loopback, RFC 1918, CGNAT, link-local or ULA.
func privateAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsValid() && (addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || cgnatPrefix.Contains(addr))
}

// privateHostName accepts a private IP literal or a LAN-only host name:
// a single label or one ending .local, .lan, .home.arpa or .internal.
func privateHostName(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return privateAddr(addr)
	}
	if !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range []string{".local", ".lan", ".home.arpa", ".internal"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// netTransport returns the transport for host.net: https to a listed
// destination goes through the configured client unchanged. http goes through
// a guarded transport whose dials must reach a private address (DNS rebinding
// guard), and https allowed only by the owner's "https://*" through one whose
// dials must reach a public address.
func (h *hostAPI) netTransport(base http.RoundTripper, patterns []string) http.RoundTripper {
	o := h.ownerNetState()
	o.once.Do(func() {
		guard := func(allow func(netip.Addr) bool, refused error) *http.Transport {
			var guarded *http.Transport
			if t, ok := base.(*http.Transport); ok && t != nil {
				guarded = t.Clone()
			} else {
				guarded = http.DefaultTransport.(*http.Transport).Clone()
			}
			guarded.Proxy = nil // a proxy would make the dial check meaningless
			guarded.DialContext = o.guardedDial(allow, refused)
			guarded.DialTLSContext = nil
			return guarded
		}
		o.private = guard(privateAddr, errPublicAddress)
		o.public = guard(publicAddr, errPrivateAddress)
	})
	return schemeTransport{https: base, http: o.private, public: o.public, patterns: patterns}
}

type schemeTransport struct {
	https    http.RoundTripper // nil = http.DefaultTransport
	http     http.RoundTripper
	public   http.RoundTripper
	patterns []string
}

func (t schemeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme == "http" {
		return t.http.RoundTrip(request)
	}
	if !connect.URLAllowed(request.URL.String(), t.patterns) {
		return t.public.RoundTrip(request)
	}
	if t.https == nil {
		return http.DefaultTransport.RoundTrip(request)
	}
	return t.https.RoundTrip(request)
}

var (
	errPublicAddress  = errors.New("plain http may only connect to a private address")
	errPrivateAddress = errors.New("https://* covers only public addresses; list a private destination by its own address")
)

// publicAddr: a global unicast address outside the private ranges.
func publicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsGlobalUnicast() && !privateAddr(addr)
}

func (o *ownerNet) guardedDial(allow func(netip.Addr) bool, refused error) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		var addrs []netip.Addr
		if literal, err := netip.ParseAddr(host); err == nil {
			addrs = []netip.Addr{literal}
		} else {
			lookup := o.lookup
			if lookup == nil {
				lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
					return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
				}
			}
			if addrs, err = lookup(ctx, host); err != nil {
				return nil, err
			}
		}
		dialer := net.Dialer{Timeout: 15 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
			parsed, err := netip.ParseAddrPort(address)
			if err != nil || !allow(parsed.Addr()) {
				return fmt.Errorf("%w: %s", refused, address)
			}
			return nil
		}}
		lastErr := fmt.Errorf("%w: %s resolves to no address", refused, host)
		for _, addr := range addrs {
			if !allow(addr) {
				lastErr = fmt.Errorf("%w: %s resolves to %s", refused, host, addr)
				continue
			}
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}
