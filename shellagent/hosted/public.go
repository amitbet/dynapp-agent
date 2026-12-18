package hosted

import (
	"errors"
	"fmt"
	"net"
	"net/http"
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
	port   int
	server *http.Server
	lan    func() []net.IP
	log    *serverLog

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
		p.serve(key, listener)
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
	public := &publicListener{port: port, log: s.log, listeners: map[string]net.Listener{},
		server: &http.Server{Handler: s.publicHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}}
	public.serve("loopback", loopback)
	if spec.LAN && s.m.opts.LANAddresses != nil {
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
	mux.HandleFunc("/_mcp/", s.serveMCP)
	mux.HandleFunc("/", s.servePublic)
	return mux
}

// publicIdentity checks an optional DynApp bearer token. ok reports
// whether the Authorization header carried a DynApp server token (valid or
// not); such a header is never passed to the guest.
func publicIdentity(kit *serverkit.Kit, r *http.Request) (identity *serverkit.Identity, dynapp bool) {
	token, present := serverkit.BearerToken(r)
	if !present || !serverkit.ServerScoped(token) {
		return nil, false
	}
	verified, err := kit.VerifyToken(token)
	if err != nil {
		return nil, true
	}
	return &verified, true
}

func (s *server) servePublic(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	pkg, kit, host := s.pkg, s.kit, s.host
	s.mu.Unlock()
	if pkg == nil || kit == nil || host == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the server is not running"})
		return
	}
	identity, dynapp := publicIdentity(kit, r)
	if dynapp {
		r.Header.Del("Authorization")
	}
	if pkg.Server.webSocketPath(r.URL.Path) && isWebSocketUpgrade(r) {
		request := s.publicRequest(r, nil)
		s.serveWebSocket(w, r, request, s.callContext(identity, true, randomID()))
		return
	}
	if host.assets.serveMount(w, r) {
		return
	}
	s.serveCall(w, r, identity, true)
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
