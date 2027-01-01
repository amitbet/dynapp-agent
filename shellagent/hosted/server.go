package hosted

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/amitbet/dynapp-agent/serverkit"
	"github.com/amitbet/dynapp-agent/shellagent/hosted/assistant"
)

const maxRequestBody = 16 << 20

// server is one installed hosted server.
type server struct {
	m       *Manager
	storeID string
	dir     string
	log     *serverLog

	// opMu serializes start and stop.
	opMu sync.Mutex

	mu        sync.Mutex
	record    installRecord
	pkg       *Package
	status    string
	startedAt int64
	lastError string
	failures  []time.Time

	// running pieces, guarded by mu; replaced only under opMu.
	kit             *serverkit.Kit
	host            *hostAPI
	sandbox         sandbox
	reads           *readPool
	listener        net.Listener
	httpServer      *http.Server
	assistant       http.Handler
	assistantCloser io.Closer
	tools           []AssistantTool
	features        map[string]bool
	// public is the server.http listener; wsHandler reports whether the
	// code handles WebSocket events.
	public    *publicListener
	wsHandler bool

	requests atomic.Int64
	errors   atomic.Int64
}

func (m *Manager) newServer(storeID string, record installRecord) *server {
	dir := m.installDir(storeID)
	s := &server{m: m, storeID: storeID, dir: dir, record: record, status: StatusStopped,
		log: newServerLog(filepath.Join(dir, "logs", "server.log"))}
	if record.Manifest != nil {
		if pkg, err := ParsePackage(record.Manifest); err == nil {
			s.pkg = pkg
		} else {
			s.lastError = err.Error()
		}
	}
	return s
}

func (s *server) packageSpec() *Package {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pkg
}

func (s *server) isActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listener != nil
}

func (s *server) entry() Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entryLocked()
}

func (s *server) entryLocked() Entry {
	entry := Entry{StoreID: s.storeID, Version: s.record.Version, RevisionID: s.record.RevisionID, InstanceID: s.record.InstanceID,
		Port: s.record.Port, PublicPort: s.publicPortLocked(), Status: s.status, Enabled: s.record.Enabled, AutoUpdate: autoUpdateOn(s.record), StartedAt: s.startedAt, LastError: s.lastError, Provides: []API{}}
	if s.pkg != nil {
		entry.Name = s.pkg.Name
		entry.SettingsPanel = slices.Contains(s.pkg.Server.Requires, CapSettings)
		entry.Provides = append(entry.Provides, s.pkg.Server.Provides...)
		if s.pkg.Icon != "" && s.record.RevisionID != "" {
			if _, err := validEntryPath(s.pkg.Icon); err == nil {
				entry.Icon = contentURL(s.m.dynerBase(), s.storeID, s.record.RevisionID, s.pkg.Icon)
			}
		}
	}
	if entry.Name == "" {
		entry.Name = s.storeID
	}
	return entry
}

// publicPortLocked is the port the server.http listener uses (0 when it
// is not running).
func (s *server) publicPortLocked() int {
	if s.public == nil {
		return 0
	}
	return s.public.port
}

func (s *server) statusInfo() StatusInfo {
	s.mu.Lock()
	info := StatusInfo{Entry: s.entryLocked(), Requests: s.requests.Load(), Errors: s.errors.Load()}
	info.Assistant.Active = s.assistant != nil
	sb := s.sandbox
	s.mu.Unlock()
	if sb != nil {
		info.MemoryBytes = sb.MemoryBytes()
	}
	return info
}

func (s *server) setStatus(status, lastError string) {
	s.mu.Lock()
	s.status = status
	if lastError != "" || status == StatusRunning {
		s.lastError = lastError
	}
	s.mu.Unlock()
}

// config returns the effective config values (defaults applied, secrets
// included).
func (s *server) config() map[string]any {
	s.mu.Lock()
	pkg := s.pkg
	s.mu.Unlock()
	if pkg == nil {
		return map[string]any{}
	}
	stored, err := readConfigFile(filepath.Join(s.dir, "config.json"))
	if err != nil {
		s.log.Add("warn", err.Error())
		stored = map[string]any{}
	}
	return effectiveConfig(pkg.Server.Config, stored)
}

// start brings the server up: sandbox, hooks, serverkit and the loopback
// listener. It is a no-op when the server is already listening.
func (s *server) start() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if !s.isActive() {
		if err := s.recoverSwap(); err != nil {
			return err
		}
	}
	return s.resumeLocked()
}
func (s *server) resumeLocked() error {
	s.mu.Lock()
	if s.listener != nil {
		s.mu.Unlock()
		return nil
	}
	pkg, record := s.pkg, s.record
	s.status = StatusStarting
	s.failures = nil
	s.mu.Unlock()
	err := s.startLocked(pkg, record)
	if err != nil {
		s.teardown()
		s.setStatus(StatusCrashed, err.Error())
		s.log.Add("error", "start failed: "+err.Error())
		return err
	}
	return nil
}

func (s *server) startLocked(pkg *Package, record installRecord) error {
	if pkg == nil {
		return errors.New("the install has no valid server manifest")
	}
	if err := s.m.compatible(pkg.Server); err != nil {
		return err
	}
	source, err := os.ReadFile(filepath.Join(s.dir, "code", filepath.FromSlash(pkg.Server.Entry)))
	if err != nil {
		return fmt.Errorf("could not read the server code: %w", err)
	}
	if source, err = unpackEntry(source); err != nil {
		return err
	}
	dataDir := filepath.Join(s.dir, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	kit, err := serverkit.New(serverkit.Config{DataDir: dataDir, Name: pkg.Name, Version: record.Version, Provides: kitAPIs(pkg.Server.Provides),
		Apps: pkg.Server.Apps, Issuer: s.m.dynerBase(), Port: record.Port, HTTPClient: s.m.opts.JWKSClient})
	if err != nil {
		return err
	}
	host := &hostAPI{spec: pkg.Server, dataDir: dataDir, log: s.log, config: s.config, scanner: s.m.scanner(), client: s.m.opts.NetClient,
		codeCacheDir: s.m.codeCache}
	if pkg.Server.Runtime == RuntimeWasm {
		host.wasmCache = newCompilationCache(s.m.codeCache, s.m.opts.Logf)
	}
	host.work.ctx, host.work.cancel = context.WithCancel(context.Background())
	if len(pkg.Server.Assets) > 0 {
		if host.assets, err = openAssets(filepath.Join(s.dir, "code"), pkg.Server.Assets); err != nil {
			host.close()
			return err
		}
	}
	if pkg.Server.MediaTranscode() {
		host.media = newMediaJobs(filepath.Join(dataDir, "transcode"), s.log)
		host.media.remux.disk = newIndexStore(host)
	}
	if pkg.Server.hasWebSockets() {
		host.ws = newWSHub()
	}
	sb, err := newSandbox(pkg.Server, source, host, s.m.opts.CallBudget)
	if err != nil {
		host.close()
		return err
	}
	s.watchService(sb)
	s.mu.Lock()
	s.kit, s.host, s.sandbox = kit, host, sb
	if record.InstanceID != kit.InstanceID() {
		s.record.InstanceID = kit.InstanceID()
		record = s.record
		s.mu.Unlock()
		_ = writeInstallRecord(filepath.Join(s.dir, "install.json"), record)
	} else {
		s.mu.Unlock()
	}
	if err := s.bootSandbox(pkg, record.InstallHookPending); err != nil {
		return err
	}
	if record.InstallHookPending {
		s.mu.Lock()
		s.record.InstallHookPending = false
		record = s.record
		s.mu.Unlock()
		_ = writeInstallRecord(filepath.Join(s.dir, "install.json"), record)
	}
	if pkg.Server.Has(PermAgent) {
		if err := s.startAssistant(pkg, record.Port); err != nil {
			s.log.Add("warn", "assistant unavailable: "+err.Error())
		}
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(record.Port)))
	if err != nil {
		return fmt.Errorf("port %d is not available: %w", record.Port, err)
	}
	httpServer := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	s.mu.Lock()
	s.listener, s.httpServer = listener, httpServer
	s.status, s.lastError, s.startedAt = StatusRunning, "", time.Now().UnixMilli()
	s.mu.Unlock()
	go func() {
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Add("error", "listener stopped: "+err.Error())
		}
	}()
	if pkg.Server.HTTP != nil {
		if err := s.startPublic(pkg); err != nil {
			return err
		}
	}
	if pkg.Server.Has(PermJobs) {
		host.work.wg.Add(1)
		go host.jobs(s, source)
	}
	if pkg.Server.Tick != nil {
		host.tick = newTickLoop(pkg.Server.Tick.Hz)
		host.work.wg.Add(1)
		go host.ticks(s)
	}
	host.startWatching(s)
	s.log.Addf("info", "running on 127.0.0.1:%d (instance %s)", record.Port, kit.InstanceID())
	s.m.logf("hosted server %s running on 127.0.0.1:%d", s.storeID, record.Port)
	if s.m.opts.OnRunning != nil {
		go s.m.opts.OnRunning(s.storeID, record.Port)
	}
	return nil
}

// bootSandbox evaluates the code, checks its shape and runs the hooks.
func (s *server) bootSandbox(pkg *Package, runInstallHook bool) error {
	s.mu.Lock()
	sb := s.sandbox
	s.mu.Unlock()
	if sb == nil {
		return errSandboxStopped
	}
	if err := sb.Start(); err != nil {
		return err
	}
	raw, err := sb.Call("check", map[string]any{})
	if err != nil {
		return err
	}
	var shape struct {
		ParallelGET []string        `json:"parallelGet"`
		Features    map[string]bool `json:"features"`
		Handle      bool            `json:"handle"`
		Assistant   bool            `json:"assistant"`
		WebSocket   bool            `json:"websocket"`
	}
	if err := json.Unmarshal(raw, &shape); err != nil {
		return err
	}
	if len(shape.Features) > 64 {
		return errors.New("at most 64 public features")
	}
	for name := range shape.Features {
		if !configKeyPattern.MatchString(name) {
			return errors.New("invalid public feature name")
		}
	}
	s.mu.Lock()
	if wasm, ok := sb.(*wasmSandbox); ok && len(shape.ParallelGET) != 0 && s.reads == nil && s.sandbox == sb {
		pool, err := newReadPool(wasm.host, wasm.code, shape.ParallelGET)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		s.reads = pool
	}
	s.features = shape.Features
	s.wsHandler = shape.WebSocket
	s.mu.Unlock()
	if !shape.Handle {
		return errors.New("the server code must define globalThis.server.handle")
	}
	if pkg.Server.Has(PermAgent) && !shape.Assistant {
		return errors.New("server.agent is declared but the code defines no server.assistant")
	}
	hookCtx := map[string]any{"storeId": s.storeID}
	if runInstallHook {
		if _, err := s.timedCall(sb, "", "hook", map[string]any{"name": "onInstall", "ctx": hookCtx}); err != nil {
			return fmt.Errorf("onInstall: %w", err)
		}
	}
	if _, err := s.timedCall(sb, "", "hook", map[string]any{"name": "onStart", "ctx": hookCtx}); err != nil {
		return fmt.Errorf("onStart: %w", err)
	}
	if pkg.Server.Has(PermAgent) {
		raw, err := sb.Call("assistant", map[string]any{})
		if err != nil {
			return fmt.Errorf("server.assistant: %w", err)
		}
		var meta struct {
			Tools []AssistantTool `json:"tools"`
		}
		_ = json.Unmarshal(raw, &meta)
		s.mu.Lock()
		s.tools = meta.Tools
		s.mu.Unlock()
	}
	return nil
}

func (s *server) startAssistant(pkg *Package, port int) error {
	factory := s.m.assistantFactory()
	if factory == nil {
		return errors.New("this agent has no assistant runtime")
	}
	s.mu.Lock()
	sb := s.sandbox
	s.mu.Unlock()
	raw, err := sb.Call("assistant", map[string]any{})
	if err != nil {
		return err
	}
	var meta struct {
		Name                 string            `json:"name"`
		Instructions         string            `json:"instructions"`
		Skills               []assistant.Skill `json:"skills"`
		CustomRoutes         bool
		StructuredCompletion bool
		DeleteSession        bool
		Complete             bool `json:"complete"`
		Prepare              bool `json:"prepare"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return err
	}
	if meta.Name == "" {
		return errors.New("server.assistant.name is required")
	}
	dataDir := filepath.Join(s.dir, "data", "assistant")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	options := AssistantOptions{Skills: meta.Skills,
		DataDir: dataDir, Name: meta.Name, Instructions: meta.Instructions, Providers: pkg.Server.AgentProviders(),
		Provider: func() string { value, _ := s.config()["agentProvider"].(string); return value },
		Runner:   &toolRunner{s: s},
		Redact:   func(text string) string { return s.currentHost().redact(text) },
		BaseURL:  func() string { return "http://127.0.0.1:" + strconv.Itoa(port) },
		Logf:     func(level, message string) { s.log.Add(level, message) },
	}
	if meta.CustomRoutes {
		options.Fallback = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := serverkit.IdentityFrom(r.Context())
			if !ok || id.Sub == "" {
				writeJSON(w, 401, map[string]string{"error": "sign in required"})
				return
			}
			s.serveJS(w, r, id)
		})
	}
	if meta.DeleteSession {
		options.DeleteSession = func(user assistant.Identity, id string) error {
			_, err := s.call("deleteSession", map[string]any{"user": user, "sessionId": id})
			return err
		}
	}
	options.StructuredCompletion = meta.StructuredCompletion
	if meta.Complete {
		options.Complete = func(ctx context.Context, id assistant.Identity, turn assistant.Turn, reply string) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			raw, err := s.call("complete", map[string]any{"ctx": map[string]any{"user": id, "turn": turn}, "reply": reply})
			var result string
			if err != nil || json.Unmarshal(raw, &result) != nil || result == "" {
				return "", errors.New("server rejected assistant result")
			}
			return result, nil
		}
	}
	if meta.Prepare {
		options.Prepare = func(ctx context.Context, id assistant.Identity, turn assistant.Turn) (assistant.Plan, error) {
			var plan assistant.Plan
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			reply, err := s.call("prepare", map[string]any{"ctx": map[string]any{"user": id, "turn": turn}})
			if err != nil {
				return plan, errors.New("assistant turn preparation failed")
			}
			err = json.Unmarshal(reply, &plan)
			return plan, err
		}
	}
	if pkg.Server.Has(PermBlobs) {
		options.Image = s.currentHost().readImage
	}
	handler, closer, err := factory(options)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.assistant, s.assistantCloser = handler, closer
	s.mu.Unlock()
	return nil
}

func (s *server) currentHost() *hostAPI {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.host == nil {
		return &hostAPI{spec: &Spec{}}
	}
	return s.host
}

// stop shuts the server down and sets status (stopped or crashed).
func (s *server) stop(status, lastError string) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.stopLocked(status, lastError)
}
func (s *server) stopLocked(status, lastError string) {
	s.mu.Lock()
	port, wasListening := s.record.Port, s.listener != nil
	s.mu.Unlock()
	s.teardown()
	s.setStatus(status, lastError)
	if wasListening {
		s.log.Add("info", "stopped")
		if s.m.opts.OnStopped != nil {
			go s.m.opts.OnStopped(s.storeID, port)
		}
	}
}

func (s *server) teardown() {
	s.mu.Lock()
	reads := s.reads
	s.reads = nil
	httpServer, sb, host, closer, public := s.httpServer, s.sandbox, s.host, s.assistantCloser, s.public
	s.listener, s.httpServer, s.sandbox, s.host, s.kit, s.public = nil, nil, nil, nil, nil, nil
	s.assistant, s.assistantCloser, s.tools = nil, nil, nil
	s.mu.Unlock()
	if host != nil && host.work.cancel != nil {
		host.work.cancel()
	}
	if closer != nil {
		_ = closer.Close()
	}
	if host != nil {
		host.ws.closeAll()
	}
	public.close()
	if httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = httpServer.Shutdown(ctx)
		cancel()
		_ = httpServer.Close()
	}
	if reads != nil {
		reads.close()
	}
	if sb != nil {
		sb.Close()
	}
	if host != nil {
		host.close()
	}
}

// call runs one sandbox call and handles timeouts and crashes: the runtime
// is rebuilt (status restarting), or after crashLimit failures in
// crashWindow the server is stopped as crashed.
func (s *server) call(kind string, input any) (json.RawMessage, error) {
	s.mu.Lock()
	sb := s.sandbox
	pkg := s.pkg
	s.mu.Unlock()
	if sb == nil {
		return nil, errSandboxStopped
	}
	if kind == "handle" || kind == "ws" {
		// A request or WebSocket event resumes paused ticks.
		defer s.currentHost().wakeTicks()
	}
	raw, err := s.timedCall(sb, "", kind, input)
	if !errors.Is(err, ErrCallTimeout) && !errors.Is(err, ErrSandboxCrashed) {
		return raw, err
	}
	s.log.Add("error", err.Error())
	s.recoverRuntime(sb, pkg, err)
	return nil, err
}

// recoverRuntime rebuilds sb after it failed with err (status
// restarting), or stops the server as crashed after crashLimit failures
// in crashWindow.
func (s *server) recoverRuntime(sb sandbox, pkg *Package, err error) {
	s.mu.Lock()
	now := time.Now()
	recent := s.failures[:0]
	for _, at := range s.failures {
		if now.Sub(at) < crashWindow {
			recent = append(recent, at)
		}
	}
	s.failures = append(recent, now)
	looping := len(s.failures) >= crashLimit
	current := s.sandbox == sb
	if current && !looping {
		s.status = StatusRestarting
	}
	s.mu.Unlock()
	if !current {
		return
	}
	if looping {
		s.log.Addf("error", "%d failures within %v; stopped until restarted", crashLimit, crashWindow)
		go s.stop(StatusCrashed, "crash loop: "+err.Error())
		return
	}
	// Transcodes and WebSocket connections belonged to the runtime that
	// failed; the new one knows nothing about them.
	if host := s.currentHost(); host != nil {
		if host.media != nil {
			host.media.reset()
		}
		host.ws.closeConns()
		// Database handles, cursors and transactions too.
		host.resetDatabases()
		// The fresh runtime has not asked to pause.
		defer host.wakeTicks()
	}
	if restartErr := s.bootSandbox(pkg, false); restartErr != nil {
		s.log.Add("error", "restart failed: "+restartErr.Error())
		go s.stop(StatusCrashed, restartErr.Error())
		return
	}
	s.mu.Lock()
	if s.sandbox == sb && s.status == StatusRestarting {
		s.status = StatusRunning
	}
	s.mu.Unlock()
	s.log.Add("info", "runtime restarted")
}

// timedCall runs one sandbox call and logs it when it reaches
// Options.SlowCall. where names the runtime ("" for the request runtime).
func (s *server) timedCall(sb sandbox, where, kind string, input any) (json.RawMessage, error) {
	threshold := s.m.opts.SlowCall
	if threshold <= 0 {
		return sb.Call(kind, input)
	}
	started := time.Now()
	raw, err := sb.Call(kind, input)
	if elapsed := time.Since(started); elapsed >= threshold {
		label := describeCall(kind, input)
		if where != "" {
			label = where + " " + label
		}
		s.log.Addf("warn", "slow call: %s took %v", label, elapsed.Round(time.Millisecond))
	}
	return raw, err
}

// describeCall names a sandbox call for logs: the kind, plus the method
// and path of a request.
func describeCall(kind string, input any) string {
	if fields, ok := input.(map[string]any); ok {
		if request, ok := fields["req"].(map[string]any); ok {
			method, _ := request["method"].(string)
			path, _ := request["path"].(string)
			return strings.TrimSpace(kind + " " + method + " " + path)
		}
		if name, ok := fields["name"].(string); ok && name != "" {
			return kind + " " + name
		}
	}
	return kind
}

// ---- HTTP ----

func (s *server) handler() http.Handler {
	s.mu.Lock()
	kit := s.kit
	s.mu.Unlock()
	mux := http.NewServeMux()
	wellKnown := kit.Handler()
	mux.Handle(serverkit.DescriptorPath, wellKnown)
	mux.Handle(serverkit.DescriptorPath+"/", wellKnown)
	mux.HandleFunc("/health", s.serveHealth)
	mux.HandleFunc("/_mcp/", s.serveMCP)
	authenticated := kit.Middleware(http.HandlerFunc(s.serveAuthenticated))
	mux.Handle("/", authenticated)
	return mux
}

func (s *server) serveHealth(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	pkg, kit, assistant := s.pkg, s.kit, s.assistant != nil
	features := s.features
	version := s.record.Version
	scanner := s.host != nil && s.host.scanner != nil
	s.mu.Unlock()
	if pkg == nil || kit == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	health := map[string]any{
		"ok": true, "name": pkg.Name, "version": version, "instanceId": kit.InstanceID(), "runtime": pkg.Server.Runtime,
		"features": map[string]bool{"dynappServer": true, "hosted": true, "assistant": assistant, "secretScan": scanner && pkg.Server.Has(PermSecrets),
			"wasmRuntime": true},
	}
	flags := health["features"].(map[string]bool)
	flags["backgroundJobs"] = pkg.Server.Has(PermJobs)
	flags["assistantSubmit"] = assistant && pkg.Server.Has(PermSubmit)
	for key, value := range features {
		if _, reserved := flags[key]; !reserved {
			flags[key] = value
		}
	}
	if s.m.opts.AgentVersion != "" {
		health["agentVersion"] = s.m.opts.AgentVersion
	}
	writeJSON(w, http.StatusOK, health)
}

// serveMCP is the unauthenticated loopback MCP endpoint; the assistant
// handler checks its per-run token.
func (s *server) serveMCP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	assistant := s.assistant
	s.mu.Unlock()
	if assistant == nil || !loopbackPeer(r) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	assistant.ServeHTTP(w, r)
}

func loopbackPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *server) serveAuthenticated(w http.ResponseWriter, r *http.Request) {
	identity, _ := serverkit.IdentityFrom(r.Context())
	s.mu.Lock()
	pkg, assistant, host := s.pkg, s.assistant, s.host
	s.mu.Unlock()
	if host != nil && host.assets.serveMount(w, r) {
		return
	}
	if pkg != nil && pkg.Server.webSocketPath(r.URL.Path, false) && isWebSocketUpgrade(r) &&
		!(pkg.Server.Has(PermAgent) && (r.URL.Path == "/v1/assistant" || strings.HasPrefix(r.URL.Path, "/v1/assistant/"))) {
		if err := checkWebSocketHandshake(r); err != nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		requestID := randomID()
		s.serveWebSocket(w, r, jsRequest(r, nil, false), s.callContext(&identity, false, requestID), func() {})
		return
	}
	if pkg != nil && pkg.Server.Has(PermAgent) && (r.URL.Path == "/v1/assistant" || strings.HasPrefix(r.URL.Path, "/v1/assistant/")) {
		if assistant == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "the assistant is not available on this machine"})
			return
		}
		user := AssistantIdentity{Sub: identity.Sub, Email: identity.Email, Name: identity.Name, Role: identity.Role}
		assistant.ServeHTTP(w, r.WithContext(WithAssistantIdentity(r.Context(), user)))
		return
	}
	s.serveJS(w, r, identity)
}

// binaryMedia reports whether a request body crosses into JS as base64.
func binaryMedia(contentType string) bool {
	media := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch {
	case strings.HasPrefix(media, "audio/"), strings.HasPrefix(media, "image/"), strings.HasPrefix(media, "video/"),
		strings.HasPrefix(media, "font/"), media == "application/octet-stream", media == "application/pdf",
		media == "application/zip", media == "application/gzip", strings.HasPrefix(media, "multipart/"):
		return true
	}
	return false
}

// jsUser is ctx.user for an HTTP request. authTime (milliseconds since the
// epoch) and amr come from a step-up identity token's auth_time and amr
// claims; authTime is null and amr empty without them.
func jsUser(identity serverkit.Identity) map[string]any {
	var authTime any
	if !identity.AuthTime.IsZero() {
		authTime = identity.AuthTime.UnixMilli()
	}
	amr := identity.AMR
	if amr == nil {
		amr = []string{}
	}
	return map[string]any{"sub": identity.Sub, "email": identity.Email, "name": identity.Name, "role": identity.Role,
		"authTime": authTime, "amr": amr}
}

func (s *server) serveJS(w http.ResponseWriter, r *http.Request, identity serverkit.Identity) {
	s.serveCall(w, r, &identity, false)
}

// jsRequest is the request object passed to handle. Public requests keep
// the authorization and cookie headers and add queryAll, remoteAddr, scheme
// and host.
func jsRequest(r *http.Request, body []byte, public bool) map[string]any {
	headers := headerMap(r.Header)
	if public {
		headers = publicHeaderMap(r.Header)
	}
	request := map[string]any{"method": r.Method, "path": r.URL.Path, "query": queryMap(r.URL.Query()), "headers": headers,
		"body": nil, "bodyBase64": nil}
	if len(body) > 0 {
		if binaryMedia(r.Header.Get("Content-Type")) || !utf8.Valid(body) {
			request["bodyBase64"] = base64.StdEncoding.EncodeToString(body)
		} else {
			request["body"] = string(body)
		}
	}
	if public {
		all := map[string][]string{}
		for key, values := range r.URL.Query() {
			all[key] = values
		}
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		request["queryAll"], request["remoteAddr"], request["scheme"], request["host"] = all, r.RemoteAddr, scheme, r.Host
	}
	return request
}

func (s *server) publicRequest(r *http.Request, body []byte) map[string]any {
	return jsRequest(r, body, true)
}

// callContext is ctx for handle: user is null on a public request without
// a DynApp token.
func (s *server) callContext(identity *serverkit.Identity, public bool, requestID string) map[string]any {
	ctx := map[string]any{"user": nil, "api": "", "requestId": requestID}
	if identity != nil {
		ctx["user"], ctx["api"] = jsUser(*identity), identity.API
	}
	if public {
		ctx["public"] = true
	}
	return ctx
}

func (s *server) serveCall(w http.ResponseWriter, r *http.Request, identity *serverkit.Identity, public bool) {
	s.serveCallWith(w, r, identity, public, nil)
}

// serveCallWith runs afterCall once the body is read and the guest has
// answered, before a streamed body starts (public admission control).
func (s *server) serveCallWith(w http.ResponseWriter, r *http.Request, identity *serverkit.Identity, public bool, afterCall func()) {
	if afterCall == nil {
		afterCall = func() {}
	}
	defer afterCall()
	s.requests.Add(1)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		s.errors.Add(1)
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body is larger than 16 MiB"})
		return
	}
	request := jsRequest(r, body, public)
	requestID := randomID()
	ctx := s.callContext(identity, public, requestID)
	input := map[string]any{"req": request, "ctx": ctx}
	s.mu.Lock()
	reads := s.reads
	s.mu.Unlock()
	var raw json.RawMessage
	if reads != nil && reads.matches(r.Method, r.URL.Path) {
		ctx["isolated"] = true
		raw, err = reads.call(r.Context(), s, input)
	} else {
		raw, err = s.call("handle", input)
	}
	request, body = nil, nil
	afterCall()
	if err != nil {
		s.errors.Add(1)
		var jsErr *JSError
		switch {
		case errors.As(err, &jsErr):
			detail := jsErr.Error()
			if jsErr.Stack != "" {
				detail += "\n" + jsErr.Stack
			}
			s.log.Addf("error", "%s %s failed (%s): %s", r.Method, r.URL.Path, requestID, detail)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error", "requestId": requestID})
		case errors.Is(err, ErrCallTimeout), serviceTimedOut(err):
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "the server took too long", "requestId": requestID})
		case errors.Is(err, errSandboxStopped):
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the server is restarting", "requestId": requestID})
		default:
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "the server failed", "requestId": requestID})
		}
		return
	}
	submitIdentity := serverkit.Identity{}
	if identity != nil {
		submitIdentity = *identity
	}
	if identity != nil && s.submitResponse(w, r, submitIdentity, raw) {
		return
	}
	if handled, err := s.writeStreamed(w, r, raw, public); handled {
		if err != nil {
			s.errors.Add(1)
			s.log.Addf("warn", "%s %s streamed body failed (%s): %v", r.Method, r.URL.Path, requestID, err)
		}
		return
	}
	if err := writeGuestResponse(w, raw, public); err != nil {
		s.errors.Add(1)
		s.log.Addf("error", "%s %s returned an invalid response (%s): %v", r.Method, r.URL.Path, requestID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error", "requestId": requestID})
	}
}

func queryMap(values url.Values) map[string]string {
	result := make(map[string]string, len(values))
	for key, list := range values {
		if len(list) > 0 {
			result[key] = list[0]
		}
	}
	return result
}

func headerMap(header http.Header) map[string]string {
	result := make(map[string]string, len(header))
	for name, values := range header {
		lower := strings.ToLower(name)
		if lower == "authorization" || lower == "cookie" || lower == "proxy-authorization" {
			continue
		}
		result[lower] = strings.Join(values, ", ")
	}
	return result
}

// publicHeaderMap keeps authorization and cookie for servers that
// authenticate their own clients (a DynApp token was already removed).
func publicHeaderMap(header http.Header) map[string]string {
	result := make(map[string]string, len(header))
	for name, values := range header {
		lower := strings.ToLower(name)
		if lower == "proxy-authorization" {
			continue
		}
		separator := ", "
		if lower == "cookie" {
			separator = "; "
		}
		result[lower] = strings.Join(values, separator)
	}
	return result
}

var blockedResponseHeaders = map[string]bool{
	"content-length": true, "transfer-encoding": true, "connection": true, "keep-alive": true, "upgrade": true,
	"trailer": true, "te": true, "proxy-authenticate": true, "set-cookie": true,
}

func writeJSResponse(w http.ResponseWriter, raw json.RawMessage) error {
	return writeGuestResponse(w, raw, false)
}

// writeGuestResponse writes a json/body/bodyBase64 response. Public
// servers may set cookies.
func writeGuestResponse(w http.ResponseWriter, raw json.RawMessage, public bool) error {
	var response struct {
		Status     *float64        `json:"status"`
		Headers    map[string]any  `json:"headers"`
		JSON       json.RawMessage `json:"json"`
		Body       *string         `json:"body"`
		BodyBase64 *string         `json:"bodyBase64"`
	}
	if string(raw) == "null" || len(raw) == 0 {
		return errors.New("server.handle returned nothing")
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return errors.New("server.handle must return an object")
	}
	status := http.StatusOK
	if response.Status != nil {
		status = int(*response.Status)
		if float64(status) != *response.Status || status < 100 || status > 599 {
			return fmt.Errorf("invalid status %v", *response.Status)
		}
	}
	var body []byte
	contentType := ""
	switch {
	case response.BodyBase64 != nil:
		data, err := base64.StdEncoding.DecodeString(*response.BodyBase64)
		if err != nil {
			return errors.New("bodyBase64 is not base64")
		}
		body, contentType = data, "application/octet-stream"
	case response.Body != nil:
		body, contentType = []byte(*response.Body), "text/plain; charset=utf-8"
	case len(response.JSON) > 0 && string(response.JSON) != "null":
		body, contentType = response.JSON, "application/json"
	}
	header := w.Header()
	applyGuestHeaders(header, response.Headers, public)
	if header.Get("Content-Type") == "" && contentType != "" {
		header.Set("Content-Type", contentType)
	}
	header.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	return nil
}

// applyGuestHeaders copies the guest's headers, minus hop-by-hop and
// framing headers. Set-Cookie passes only for public servers; an array
// value sets the header once per element.
func applyGuestHeaders(header http.Header, headers map[string]any, public bool) {
	for name, value := range headers {
		lower := strings.ToLower(name)
		if lower == "set-cookie" && !public || lower != "set-cookie" && blockedResponseHeaders[lower] || !validHeaderName(name) {
			continue
		}
		values := []any{value}
		if list, ok := value.([]any); ok {
			values = list
		}
		header.Del(name)
		for _, item := range values {
			text := fmt.Sprint(item)
			if strings.ContainsAny(text, "\r\n\x00") {
				continue
			}
			header.Add(name, text)
		}
	}
}

func validHeaderName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func randomID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func kitAPIs(list []API) []serverkit.API {
	result := make([]serverkit.API, 0, len(list))
	for _, api := range list {
		result = append(result, serverkit.API{API: api.API, V: api.V})
	}
	return result
}

func validEntryPath(file string) (string, error) {
	if file == "" || strings.HasPrefix(file, "/") || strings.Contains(file, "\\") {
		return "", errors.New("invalid path")
	}
	for _, part := range strings.Split(file, "/") {
		if part == "" || part == "." || part == ".." || !entrySegment.MatchString(part) {
			return "", errors.New("invalid path")
		}
	}
	return file, nil
}

// ---- assistant tool runner ----

// toolRunner implements AssistantToolRunner on the server's sandbox.
type toolRunner struct{ s *server }

func (t *toolRunner) Tools() []AssistantTool {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	return append([]AssistantTool(nil), t.s.tools...)
}

func (t *toolRunner) Call(ctx context.Context, user AssistantIdentity, name string, args json.RawMessage) (json.RawMessage, error) {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	var decoded any
	if err := json.Unmarshal(args, &decoded); err != nil {
		return nil, errors.New("tool arguments must be JSON")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := t.s.call("tool", map[string]any{"name": name, "args": decoded,
		// Assistant tool calls run later than the request that started them,
		// so they never carry step-up proof: authTime is null, amr empty.
		"ctx": map[string]any{"turn": assistant.TurnFrom(ctx), "user": map[string]any{"sub": user.Sub, "email": user.Email, "name": user.Name, "role": user.Role,
			"authTime": nil, "amr": []string{}}}})
	if err != nil {
		return nil, err
	}
	host := t.s.currentHost()
	if !host.spec.Has(PermSecrets) {
		return raw, nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return json.Marshal(redactStrings(value, host.redact))
}

// redactStrings applies redact to every string in a decoded JSON value.
func redactStrings(value any, redact func(string) string) any {
	switch typed := value.(type) {
	case string:
		return redact(typed)
	case []any:
		for i := range typed {
			typed[i] = redactStrings(typed[i], redact)
		}
		return typed
	case map[string]any:
		for key, item := range typed {
			typed[key] = redactStrings(item, redact)
		}
		return typed
	}
	return value
}

// submitResponse delegates only an authenticated POST to the existing
// session message handler. The guest never selects a user, URL or method.
func (s *server) submitResponse(w http.ResponseWriter, r *http.Request, id serverkit.Identity, raw json.RawMessage) bool {
	var response struct {
		Submit json.RawMessage `json:"submit"`
	}
	if json.Unmarshal(raw, &response) != nil || len(response.Submit) == 0 {
		return false
	}
	s.mu.Lock()
	handler, pkg := s.assistant, s.pkg
	s.mu.Unlock()
	if r.Method != "POST" || handler == nil || pkg == nil || !pkg.Server.Has(PermSubmit) || !pkg.Server.Has(PermAgent) {
		writeJSON(w, 403, map[string]string{"error": "assistant submission not permitted"})
		return true
	}
	var sub struct {
		SessionID string
		Message   json.RawMessage
	}
	if json.Unmarshal(response.Submit, &sub) != nil || len(sub.SessionID) != 32 || len(sub.Message) == 0 {
		writeJSON(w, 400, map[string]string{"error": "invalid submission"})
		return true
	}
	if _, err := hex.DecodeString(sub.SessionID); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid session id"})
		return true
	}
	ctx := WithAssistantIdentity(r.Context(), AssistantIdentity{Sub: id.Sub, Email: id.Email, Name: id.Name, Role: id.Role})
	req, _ := http.NewRequestWithContext(ctx, "POST", "/v1/assistant/sessions/"+sub.SessionID+"/messages", strings.NewReader(string(sub.Message)))
	handler.ServeHTTP(w, req)
	return true
}
