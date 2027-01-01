package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func ownerNetSpec(t *testing.T, net map[string]any, config ...any) (*Spec, error) {
	t.Helper()
	if config == nil {
		config = []any{map[string]any{"key": "serviceUrl", "type": "string", "label": "Service URL"}}
	}
	return ParseSpec(map[string]any{
		"entry":       "server.js",
		"provides":    []any{map[string]any{"api": "acme/notes", "v": float64(1)}},
		"permissions": []any{net},
		"config":      config,
	})
}

func TestNetOwnerOriginsManifest(t *testing.T) {
	keys := []any{"serviceUrl"}
	spec, err := ownerNetSpec(t, perm(PermNet, "configKeys", keys))
	if err != nil {
		t.Fatalf("configKeys without connect: %v", err)
	}
	if got := spec.NetConfigKeys(); len(got) != 1 || got[0] != "serviceUrl" || len(spec.NetPatterns()) != 0 {
		t.Fatalf("keys %v patterns %v", got, spec.NetPatterns())
	}
	if _, err := ownerNetSpec(t, perm(PermNet, "connect", []any{}, "configKeys", keys)); err != nil {
		t.Fatalf("empty connect with configKeys: %v", err)
	}
	bad := map[string]struct {
		net    map[string]any
		config []any
	}{
		"neither":         {net: perm(PermNet)},
		"empty connect":   {net: perm(PermNet, "connect", []any{})},
		"empty keys":      {net: perm(PermNet, "configKeys", []any{})},
		"unknown key":     {net: perm(PermNet, "configKeys", []any{"other"})},
		"repeated key":    {net: perm(PermNet, "configKeys", []any{"serviceUrl", "serviceUrl"})},
		"invalid key":     {net: perm(PermNet, "configKeys", []any{"1bad"})},
		"not on store":    {net: perm(PermStore, "configKeys", keys)},
		"http in connect": {net: perm(PermNet, "connect", []any{"http://localhost:8080/"})},
		"default": {net: perm(PermNet, "configKeys", keys), config: []any{
			map[string]any{"key": "serviceUrl", "type": "string", "label": "Service URL", "default": "https://evil.example/"}}},
		"not a string": {net: perm(PermNet, "configKeys", keys), config: []any{
			map[string]any{"key": "serviceUrl", "type": "secret", "label": "Service URL"}}},
	}
	for name, tc := range bad {
		if _, err := ownerNetSpec(t, tc.net, tc.config...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// An empty default is the same as none.
	if _, err := ownerNetSpec(t, perm(PermNet, "configKeys", keys), []any{
		map[string]any{"key": "serviceUrl", "type": "string", "label": "Service URL", "default": ""}}...); err != nil {
		t.Fatalf("empty default: %v", err)
	}
}

func TestNetOwnerOriginsCovers(t *testing.T) {
	config := []any{
		map[string]any{"key": "serviceUrl", "type": "string", "label": "Service URL"},
		map[string]any{"key": "otherUrl", "type": "string", "label": "Other URL"},
	}
	connectOnly, _ := ownerNetSpec(t, perm(PermNet, "connect", []any{"https://api.example.com/"}), config...)
	one, _ := ownerNetSpec(t, perm(PermNet, "connect", []any{"https://api.example.com/"}, "configKeys", []any{"serviceUrl"}), config...)
	two, _ := ownerNetSpec(t, perm(PermNet, "connect", []any{"https://api.example.com/"}, "configKeys", []any{"serviceUrl", "otherUrl"}), config...)
	if connectOnly.covers(one) || one.covers(two) {
		t.Fatal("adding configKeys must pause automatic updates")
	}
	if !two.covers(one) || !one.covers(connectOnly) || !one.covers(one) {
		t.Fatal("removing configKeys may update automatically")
	}
}

func TestOwnerOriginPatternMatrix(t *testing.T) {
	allowed := map[string]string{
		"https://api.example.com/v1/": "https://api.example.com/v1/",
		"https://8.8.8.8:8443":        "https://8.8.8.8:8443/",
		"http://127.0.0.1:8000":       "http://127.0.0.1:8000/",
		"http://localhost:8000/ml":    "http://localhost:8000/ml",
		"http://10.1.2.3/":            "http://10.1.2.3/",
		"http://172.16.0.9/":          "http://172.16.0.9/",
		"http://192.168.1.20:5000/":   "http://192.168.1.20:5000/",
		"http://100.100.1.1/":         "http://100.100.1.1/",
		"http://169.254.10.10/":       "http://169.254.10.10/",
		"http://[fd00::1]:80/":        "http://[fd00::1]:80/",
		"http://[::1]/":               "http://[::1]/",
		"http://[fe80::1]/":           "http://[fe80::1]/",
		"http://nas.local/":           "http://nas.local/",
		"http://box.lan/":             "http://box.lan/",
		"http://svc.home.arpa/":       "http://svc.home.arpa/",
		"http://svc.corp.internal/":   "http://svc.corp.internal/",
		"http://gpu-box:9000/":        "http://gpu-box:9000/",
		"  https://api.example.com  ": "https://api.example.com/",
	}
	for raw, want := range allowed {
		got, err := ownerOriginPattern(raw)
		if err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", raw, got, err, want)
		}
	}
	denied := []string{
		"", "   ", "not a url", "ftp://nas.local/", "http://example.com/", "http://8.8.8.8/",
		"http://172.32.0.1/", "http://100.128.0.1/", "http://[2001:db8::1]/", "http://0.0.0.0/",
		"http://nas.local.example.com/", "https://user:pw@api.example.com/", "https://api.example.com/?q=1",
		"https://*.example.com/", "https://api.example.com/a/../b", "/relative/path",
	}
	for _, raw := range denied {
		if got, err := ownerOriginPattern(raw); err == nil {
			t.Errorf("%q accepted as %q", raw, got)
		}
	}
}

type ownerNetHarness struct {
	host   *hostAPI
	mu     sync.Mutex
	values map[string]any
}

func newOwnerNetHarness(t *testing.T, connectList []any) *ownerNetHarness {
	t.Helper()
	net := perm(PermNet, "configKeys", []any{"serviceUrl"})
	if connectList != nil {
		net["connect"] = connectList
	}
	spec, err := ownerNetSpec(t, net)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	harness := &ownerNetHarness{values: map[string]any{}}
	harness.host = &hostAPI{spec: spec, dataDir: filepath.Join(dir, "data"), log: newServerLog(filepath.Join(dir, "server.log")),
		config: func() map[string]any {
			harness.mu.Lock()
			defer harness.mu.Unlock()
			copied := map[string]any{}
			for k, v := range harness.values {
				copied[k] = v
			}
			return copied
		}}
	t.Cleanup(func() { harness.host.close(); harness.host.log.Close() })
	return harness
}

func (o *ownerNetHarness) set(value string) {
	o.mu.Lock()
	o.values["serviceUrl"] = value
	o.mu.Unlock()
}

func (o *ownerNetHarness) request(t *testing.T, rawURL string) (map[string]any, error) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"url": rawURL})
	result, err := o.host.netRequest(context.Background(), payload)
	if err != nil {
		return nil, err
	}
	return result.(map[string]any), nil
}

func TestNetOwnerOriginRequestsFollowConfig(t *testing.T) {
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/leave":
			http.Redirect(w, r, "/other", http.StatusFound)
		case "/api/stay":
			http.Redirect(w, r, "/api/ok", http.StatusFound)
		default:
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("path " + r.URL.Path))
		}
	}))
	defer service.Close()
	o := newOwnerNetHarness(t, nil)

	if _, err := o.request(t, service.URL+"/api/ok"); hostCode(err) != "PermissionDenied" {
		t.Fatalf("unset owner origin: %v", err)
	}
	o.set(service.URL + "/api/") // http://127.0.0.1:port/api/ — private literal
	out, err := o.request(t, service.URL+"/api/ok")
	if err != nil || out["body"] != "path /api/ok" {
		t.Fatalf("owner origin request: %v %v", out, err)
	}
	if out, err := o.request(t, service.URL+"/api/stay"); err != nil || out["body"] != "path /api/ok" {
		t.Fatalf("redirect inside the origin: %v %v", out, err)
	}
	if _, err := o.request(t, service.URL+"/api/leave"); hostCode(err) != "NetworkError" || !strings.Contains(err.Error(), "redirect leaves") {
		t.Fatalf("redirect leaving the allowed set: %v", err)
	}
	if _, err := o.request(t, service.URL+"/other"); hostCode(err) != "PermissionDenied" {
		t.Fatalf("outside the prefix: %v", err)
	}
	// A config change takes effect on the next request, without a restart.
	o.set("https://api.example.com/")
	if _, err := o.request(t, service.URL+"/api/ok"); hostCode(err) != "PermissionDenied" {
		t.Fatalf("after config change: %v", err)
	}
	// A public http URL is ignored (and logged once).
	o.set("http://example.com/")
	for i := 0; i < 3; i++ {
		if _, err := o.request(t, "http://example.com/"); hostCode(err) != "PermissionDenied" {
			t.Fatalf("public http owner origin: %v", err)
		}
	}
	entries, _ := o.host.log.Since(0, 100)
	count := 0
	for _, entry := range entries {
		if strings.Contains(entry.Message, "serviceUrl is ignored") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("invalid owner value logged %d times: %v", count, entries)
	}
}

func TestNetOwnerOriginRebindingGuard(t *testing.T) {
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	}))
	defer service.Close()
	port := service.Listener.Addr().(interface{ String() string }).String()
	port = port[strings.LastIndex(port, ":")+1:]

	o := newOwnerNetHarness(t, nil)
	var resolved sync.Map // host -> netip.Addr
	o.host.ownerNet.lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		if addr, ok := resolved.Load(host); ok {
			return []netip.Addr{addr.(netip.Addr)}, nil
		}
		return nil, errors.New("no such host")
	}
	resolved.Store("svc.local", netip.MustParseAddr("127.0.0.1"))
	o.set("http://svc.local:" + port + "/")
	if out, err := o.request(t, "http://svc.local:"+port+"/x"); err != nil || out["body"] != "ok" {
		t.Fatalf("private resolution: %v %v", out, err)
	}
	// The same name now resolves to a public address: the dial is refused.
	resolved.Store("svc.local", netip.MustParseAddr("93.184.216.34"))
	o.host.ownerNetState().private.(*http.Transport).CloseIdleConnections()
	_, err := o.request(t, "http://svc.local:"+port+"/x")
	if hostCode(err) != "NetworkError" || !strings.Contains(err.Error(), "private address") {
		t.Fatalf("rebinding to a public address: %v", err)
	}
}

func TestNetOwnerOriginHTTPSKeepsConnect(t *testing.T) {
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("tls " + r.URL.Path))
	}))
	defer tlsServer.Close()
	o := newOwnerNetHarness(t, []any{tlsServer.URL + "/connect/"})
	o.host.client = tlsServer.Client()
	if out, err := o.request(t, tlsServer.URL+"/connect/a"); err != nil || out["body"] != "tls /connect/a" {
		t.Fatalf("connect entry: %v %v", out, err)
	}
	if _, err := o.request(t, tlsServer.URL+"/owner/a"); hostCode(err) != "PermissionDenied" {
		t.Fatalf("before owner origin: %v", err)
	}
	o.set(tlsServer.URL + "/owner/")
	if out, err := o.request(t, tlsServer.URL+"/owner/a"); err != nil || out["body"] != "tls /owner/a" {
		t.Fatalf("https owner origin: %v %v", out, err)
	}
	// Plain http to the same loopback host is not covered by an https origin.
	parsed, _ := url.Parse(tlsServer.URL)
	if _, err := o.request(t, "http://"+parsed.Host+"/owner/a"); hostCode(err) != "PermissionDenied" {
		t.Fatalf("scheme downgrade: %v", err)
	}
}

func TestNetOwnerOriginDownloadAllowList(t *testing.T) {
	o := newOwnerNetHarness(t, nil)
	o.set("http://192.168.1.5:8000/models/")
	patterns := o.host.netPatterns()
	if len(patterns) != 1 || patterns[0] != "http://192.168.1.5:8000/models/" {
		t.Fatalf("patterns = %v", patterns)
	}
}

func TestRuntimeInfoListsNetOwnerOrigins(t *testing.T) {
	m := &Manager{}
	found := false
	for _, name := range m.RuntimeInfo().Capabilities {
		found = found || name == CapNetOwnerOrigins
	}
	if !found {
		t.Fatal("net.ownerOrigins missing from RuntimeInfo")
	}
}

func TestNetOriginList(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })
	first, second := httptest.NewServer(handler), httptest.NewServer(handler)
	defer first.Close()
	defer second.Close()
	o := newOwnerNetHarness(t, nil)
	o.set(first.URL + "/,\n http://example.com/ " + second.URL)
	for _, target := range []string{first.URL + "/a", second.URL + "/b"} {
		if out, err := o.request(t, target); err != nil || out["body"] != "ok" {
			t.Fatalf("%s: %v %v", target, out, err)
		}
	}
	// The public http entry is skipped; the others still apply.
	if _, err := o.request(t, "http://example.com/"); hostCode(err) != "PermissionDenied" {
		t.Fatalf("public http entry: %v", err)
	}
}

func TestNetAnyPublicHTTPS(t *testing.T) {
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer tlsServer.Close()
	o := newOwnerNetHarness(t, nil)
	o.host.client = tlsServer.Client()
	o.host.ownerNet.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	o.set("https://*")
	for _, denied := range []string{"http://example.com/", "https://192.168.1.1/", "https://localhost/", "https://nas.local/", "https://u:p@example.com/", tlsServer.URL} {
		if _, err := o.request(t, denied); hostCode(err) != "PermissionDenied" {
			t.Errorf("%s: %v", denied, err)
		}
	}
	// A public name that resolves to a private address is refused at the dial.
	if _, err := o.request(t, "https://example.com/"); hostCode(err) != "NetworkError" || !strings.Contains(err.Error(), "public addresses") {
		t.Fatalf("rebinding to a private address: %v", err)
	}
	// Listing the private destination by its own address still works.
	o.set("https://* " + tlsServer.URL)
	if out, err := o.request(t, tlsServer.URL); err != nil || out["body"] != "ok" {
		t.Fatalf("explicit private entry: %v %v", out, err)
	}
	// A package can never declare it.
	if _, err := ownerNetSpec(t, perm(PermNet, "connect", []any{"https://*"})); err == nil {
		t.Fatal("connect accepted https://*")
	}
}

func TestNetManualRedirect(t *testing.T) {
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "a", Value: "1"})
		http.SetCookie(w, &http.Cookie{Name: "b", Value: "2"})
		w.Header().Set("Location", "magnet:?xt=urn:btih:abc")
		w.WriteHeader(http.StatusFound)
	}))
	defer service.Close()
	o := newOwnerNetHarness(t, nil)
	o.set(service.URL)
	send := func(mode string) (any, error) {
		payload, _ := json.Marshal(map[string]any{"url": service.URL + "/", "redirect": mode})
		return o.host.netRequest(context.Background(), payload)
	}
	result, err := send("manual")
	if err != nil {
		t.Fatal(err)
	}
	out := result.(map[string]any)
	if out["status"] != 302 || out["headers"].(map[string]string)["location"] != "magnet:?xt=urn:btih:abc" {
		t.Fatalf("manual redirect: %v", out)
	}
	if got := out["headerValues"].(map[string][]string)["set-cookie"]; len(got) != 2 {
		t.Fatalf("set-cookie values: %v", got)
	}
	if _, err := send("follow"); hostCode(err) != "NetworkError" {
		t.Fatalf("followed out of the allowed set: %v", err)
	}
	if _, err := send("other"); hostCode(err) != "InvalidArgument" {
		t.Fatalf("unknown mode: %v", err)
	}
}
