package hosted

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/amitbet/dynapp-agent/serverkit"
)

// The server.http public listener (section 4c). It routes like the
// loopback port, except that requests reach the guest without serverkit
// authentication: a valid DynApp bearer token still yields ctx.user, and
// the guest authenticates everything else itself.

const publicRescanInterval = 15 * time.Second

// publicListener serves one handler on loopback and, with lan, on every
// LAN address the agent serves (one socket per address, rescanned).
type publicListener struct {
	port      int
	admission *publicAdmission
	server    *http.Server
	lan       func() []net.IP
	log       *serverLog

	mu        sync.Mutex
	listeners map[string]net.Listener
	closed    bool
	stop      chan struct{}
	done      chan struct{}
}

func (p *publicListener) serve(key string, listener net.Listener) {
	p.listeners[key] = listener
	go func() {
		if err := p.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			p.log.Addf("warn", "public listener %s stopped: %v", listener.Addr(), err)
		}
	}()
}

// syncLAN binds new LAN addresses and closes sockets for addresses that
// went away. Loopback is never touched.
func (p *publicListener) syncLAN() {
	if p.lan == nil {
		return
	}
	wanted := map[string]net.IP{}
	for _, ip := range p.lan() {
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}
		wanted[ip.String()] = ip
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	for key, listener := range p.listeners {
		if key == "loopback" {
			continue
		}
		if _, ok := wanted[key]; !ok {
			_ = listener.Close()
			delete(p.listeners, key)
		}
	}
	for key, ip := range wanted {
		if _, ok := p.listeners[key]; ok {
			continue
		}
		listener, err := net.Listen("tcp", net.JoinHostPort(ip.String(), strconv.Itoa(p.port)))
		if err != nil {
			p.log.Addf("warn", "public listener could not bind %s:%d: %v", ip, p.port, err)
			continue
		}
		// Closing a LAN socket (the address went away or LAN access was
		// turned off) also ends the connections it accepted.
		p.serve(key, &trackedListener{Listener: listener, conns: map[*trackedConn]struct{}{}})
	}
}

func (p *publicListener) rescan() {
	defer close(p.done)
	ticker := time.NewTicker(publicRescanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			p.syncLAN()
		}
	}
}

// addresses lists the bound addresses.
func (p *publicListener) addresses() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	result := make([]string, 0, len(p.listeners))
	for _, listener := range p.listeners {
		result = append(result, listener.Addr().String())
	}
	sort.Strings(result)
	return result
}

func (p *publicListener) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	if p.stop != nil {
		close(p.stop)
		<-p.done
	}
	_ = p.server.Close()
	p.mu.Lock()
	for key, listener := range p.listeners {
		_ = listener.Close()
		delete(p.listeners, key)
	}
	p.mu.Unlock()
}

// startPublic opens the server.http listener: http.port when it is free,
// else the install's stable fallback port from the agent's range.
func (s *server) startPublic(pkg *Package) error {
	spec := pkg.Server.HTTP
	listen := func(port int) (net.Listener, error) {
		return net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
	var loopback net.Listener
	var err error
	port := spec.Port
	// Keep the fallback across restarts even when the other service is temporarily offline.
	s.mu.Lock()
	previous := s.record.PublicPort
	s.mu.Unlock()
	if previous != 0 && s.m.portFree(previous, s.storeID) {
		port = previous
	}
	if port > 0 {
		loopback, err = listen(port)
	}
	if loopback == nil {
		s.mu.Lock()
		fallback := s.record.PublicPort
		s.mu.Unlock()
		if fallback == 0 || !s.m.portFree(fallback, s.storeID) {
			if fallback, err = s.m.allocatePort(s.storeID); err != nil {
				return fmt.Errorf("no port for the public listener: %w", err)
			}
			s.mu.Lock()
			s.record.PublicPort = fallback
			record := s.record
			s.mu.Unlock()
			writeErr := writeInstallRecord(filepath.Join(s.dir, "install.json"), record)
			s.m.mu.Lock()
			delete(s.m.reserved, fallback)
			s.m.mu.Unlock()
			if writeErr != nil {
				return writeErr
			}
		}
		if spec.Port > 0 {
			s.log.Addf("warn", "port %d is busy; the public listener uses %d", spec.Port, fallback)
		}
		port = fallback
		if loopback, err = listen(port); err != nil {
			return fmt.Errorf("public port %d is not available: %w", port, err)
		}
	}
	public := &publicListener{port: port, log: s.log, listeners: map[string]net.Listener{}, admission: newPublicAdmission(),
		server: &http.Server{Handler: s.publicHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: publicHeaderBytes}}
	public.serve("loopback", loopback)
	// A change to the owner's config restarts the server, and with it
	// this listener, so the LAN switch (lanConfigKey) is read here.
	if pkg.Server.PublicLAN(s.config()) && s.m.opts.LANAddresses != nil {
		public.lan = s.m.opts.LANAddresses
		public.syncLAN()
		public.stop, public.done = make(chan struct{}), make(chan struct{})
		go public.rescan()
	}
	s.mu.Lock()
	s.public = public
	s.mu.Unlock()
	s.log.Addf("info", "public HTTP on %v", public.addresses())
	return nil
}

func (s *server) publicHandler() http.Handler {
	s.mu.Lock()
	kit := s.kit
	s.mu.Unlock()
	mux := http.NewServeMux()
	wellKnown := kit.Handler()
	mux.Handle(serverkit.DescriptorPath, wellKnown)
	mux.Handle(serverkit.DescriptorPath+"/", wellKnown)
	mux.HandleFunc("/health", s.serveHealth)
	mux.HandleFunc("/.dynapp/open/", dashboardHandler(kit.InstanceID()))
	mux.HandleFunc("/_mcp/", s.serveMCP)
	mux.HandleFunc("/", s.servePublic)
	return mux
}

// publicIdentity checks an optional DynApp bearer token. ok reports
// whether the Authorization header carried a DynApp server token (valid or
// not); such a header is never passed to the guest.
// errAmbiguousAuthorization rejects requests that carry a DynApp bearer
// together with other Authorization values: the token must never reach
// the guest, and which credential wins would be ambiguous.
var errAmbiguousAuthorization = errors.New("send one Authorization header")

// publicIdentity checks an optional DynApp bearer token. dynapp reports
// whether any Authorization value carried a DynApp server token (valid or
// not); the caller removes the header so it never reaches the guest.
func publicIdentity(kit *serverkit.Kit, r *http.Request) (identity *serverkit.Identity, dynapp bool, err error) {
	values := r.Header.Values("Authorization")
	var tokens []string
	pieces := 0
	for _, value := range values {
		for _, piece := range strings.Split(value, ",") {
			piece = strings.TrimSpace(piece)
			if piece == "" {
				continue
			}
			pieces++
			if len(piece) > 7 && strings.EqualFold(piece[:7], "Bearer ") {
				if token := strings.TrimSpace(piece[7:]); serverkit.ServerScoped(token) {
					tokens = append(tokens, token)
				}
			}
		}
	}
	if len(tokens) == 0 {
		return nil, false, nil
	}
	if len(tokens) > 1 || pieces > 1 {
		return nil, true, errAmbiguousAuthorization
	}
	verified, verifyErr := kit.VerifyToken(tokens[0])
	if verifyErr != nil {
		return nil, true, nil
	}
	return &verified, true, nil
}

// Public admission control: the sandbox serializes calls, so requests
// waiting for it hold their bodies in memory. Bound both.
const (
	maxPublicInFlight  = 16
	maxPublicBodyBytes = 64 << 20
	publicBodyTimeout  = 60 * time.Second
	publicHeaderBytes  = 64 << 10
)

type publicAdmission struct {
	slots chan struct{}
	mu    sync.Mutex
	bytes int64
}

func newPublicAdmission() *publicAdmission {
	return &publicAdmission{slots: make(chan struct{}, maxPublicInFlight)}
}

// admit reserves a slot and body bytes; release returns them (idempotent).
func (a *publicAdmission) admit(r *http.Request) (release func(), status int) {
	size := r.ContentLength
	if size > maxRequestBody {
		return nil, http.StatusRequestEntityTooLarge
	}
	if size < 0 {
		size = maxRequestBody
	}
	select {
	case a.slots <- struct{}{}:
	default:
		return nil, http.StatusServiceUnavailable
	}
	a.mu.Lock()
	if a.bytes+size > maxPublicBodyBytes {
		a.mu.Unlock()
		<-a.slots
		return nil, http.StatusServiceUnavailable
	}
	a.bytes += size
	a.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			a.bytes -= size
			a.mu.Unlock()
			<-a.slots
		})
	}, 0
}

func (s *server) servePublic(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	pkg, kit, host, public := s.pkg, s.kit, s.host, s.public
	s.mu.Unlock()
	if pkg == nil || kit == nil || host == nil || public == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the server is not running"})
		return
	}
	identity, dynapp, err := publicIdentity(kit, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if dynapp {
		r.Header.Del("Authorization")
	}
	if host.assets.serveMount(w, r) {
		return
	}
	webSocket := pkg.Server.webSocketPath(r.URL.Path, true) && isWebSocketUpgrade(r)
	if webSocket {
		if err := checkWebSocketHandshake(r); err != nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
	}
	release, status := public.admission.admit(r)
	if release == nil {
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "1")
		}
		writeJSON(w, status, map[string]string{"error": "the server is busy"})
		return
	}
	defer release()
	if webSocket {
		s.serveWebSocket(w, r, s.publicRequest(r, nil), s.callContext(identity, true, randomID()), release)
		return
	}
	// Bound the time a client may take to send its body.
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(publicBodyTimeout))
	s.serveCallWith(w, r, identity, true, func() {
		_ = controller.SetReadDeadline(time.Time{})
		release()
	})
}

// checkWebSocketHandshake validates the upgrade and the origin before the
// guest sees the connection: a browser Origin must match the host.
func checkWebSocketHandshake(r *http.Request) error {
	if r.Header.Get("Sec-WebSocket-Version") != "13" {
		return errors.New("unsupported WebSocket version")
	}
	key, err := base64.StdEncoding.DecodeString(r.Header.Get("Sec-WebSocket-Key"))
	if err != nil || len(key) != 16 {
		return errors.New("invalid WebSocket key")
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return nil
	}
	parsed, err := url.Parse(origin)
	if err != nil || !strings.EqualFold(parsed.Host, r.Host) {
		return errors.New("the WebSocket origin does not match the host")
	}
	return nil
}

func isWebSocketUpgrade(r *http.Request) bool {
	return r.Method == http.MethodGet && headerHasToken(r.Header, "Connection", "upgrade") && headerHasToken(r.Header, "Upgrade", "websocket")
}

func headerHasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// trackedListener closes the connections it accepted when it is closed,
// so revoking an address revokes established clients too (WebSockets
// and keep-alive connections included).
type trackedListener struct {
	net.Listener
	mu     sync.Mutex
	conns  map[*trackedConn]struct{}
	closed bool
}

type trackedConn struct {
	net.Conn
	owner *trackedListener
	once  sync.Once
}

func (l *trackedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tracked := &trackedConn{Conn: conn, owner: l}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	l.conns[tracked] = struct{}{}
	l.mu.Unlock()
	return tracked, nil
}

func (l *trackedListener) Close() error {
	err := l.Listener.Close()
	l.mu.Lock()
	l.closed = true
	conns := make([]*trackedConn, 0, len(l.conns))
	for conn := range l.conns {
		conns = append(conns, conn)
	}
	l.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	return err
}

// open counts the connections still open (tests).
func (l *trackedListener) open() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.conns)
}

func (c *trackedConn) Close() error {
	var err error
	c.once.Do(func() {
		err = c.Conn.Close()
		c.owner.mu.Lock()
		delete(c.owner.conns, c)
		c.owner.mu.Unlock()
	})
	return err
}
