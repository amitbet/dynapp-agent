// Package shellagent implements the headless DynApp Shell agent.
//
// Its loopback WebSocket protocol intentionally matches the existing
// RemoteEnvironmentServer protocol. That lets the PWA Shell keep its existing
// appShell injectables while Electron is migrated capability by capability.
package shellagent

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/browser"
	"github.com/amitbet/dynapp-agent/shellagent/fs"
	"github.com/amitbet/dynapp-agent/shellagent/hosted"
	"github.com/amitbet/dynapp-agent/shellagent/portmap"
	"github.com/amitbet/dynapp-agent/shellagent/proc"
	"nhooyr.io/websocket"
)

const remoteStateSyncInterval = 5 * time.Second

const (
	// ProtocolVersion is the current remote-environment wire protocol. The
	// agent still accepts v1 clients during the rollout.
	ProtocolVersion       = 2
	LegacyProtocolVersion = 1
	DefaultAddress        = "127.0.0.1:9011"
	RemotePath            = "/dynapp-remote"
	maxReadBytes          = 20 * 1024 * 1024
	maxWriteBytes         = 20 * 1024 * 1024
	maxChunkBytes         = 320 * 1024
)

// Server is the local, unprivileged-by-default environment provider. It is
// deliberately usable in-process in tests and as a background OS service.
type Server struct {
	Address string
	// relayAccessRefresh replaces IssueRelayTicket when a relay re-reads the
	// accepted access tokens (tests).
	relayAccessRefresh func(context.Context, Config) (RelayConnection, error)
	// networkCategory caches the OS network trust level for the settings page.
	networkCategory networkCategoryCache
	// networkPath caches the firewall and route checks for the LAN listener.
	networkPath networkPathCache
	StateDir    string
	// SelfUpdate controls the optional GitHub release poller. The command
	// package supplies the callback that restarts the process after a verified
	// binary has been staged.
	SelfUpdate SelfUpdateConfig
	// RetryBind makes ListenAndServe wait out a port that is unavailable
	// instead of failing (see bind_retry.go). The per-user agent sets it.
	RetryBind bool
	// Config is optional for a local-only agent. When enrolled with relay
	// enabled it starts the account-configured hosted connection as well.
	Config Config
	// AccountToken is the signed-in Dyner user bearer token used to create
	// device credentials the same way Electron does. It is never persisted in
	// the agent config and never exposed over the privileged protocol.
	AccountToken string
	// AccountAuthPath overrides where a browser sign-in from the settings page
	// stores the Dyner account record. Empty means DefaultDynerAuthPath.
	AccountAuthPath string
	// DynerHTTPClient is used for unauthenticated app lookups during pairing.
	DynerHTTPClient *http.Client

	mu                 sync.Mutex
	registrationMu     sync.Mutex
	http               *http.Server
	relayCancel        context.CancelFunc
	relayWantedAt      time.Time
	relayActivityAt    time.Time
	iceCancel          context.CancelFunc
	iceContext         context.Context
	identitySyncCancel context.CancelFunc
	iceMu              sync.Mutex
	iceGeneration      uint64
	activeICESessions  map[string]uint64
	selfUpdateCancel   context.CancelFunc
	selfUpdateConfig   SelfUpdateConfig // resolved by startSelfUpdater
	updateNowVersion   string           // guarded by updateMu: version selected by a manual update
	updateForce        atomic.Bool      // set by `--update --force`: stop waiting for bridges
	updateBridgeWait   time.Time        // guarded by updateMu: when a bridge wait gives up, zero when not waiting
	updateError        string           // guarded by updateMu: why the last update attempt failed
	packaged           *packagedInstall // set by startSelfUpdater when apt owns the binary
	cliUpdateCancel    context.CancelFunc
	lanClose           func() error
	bindStop           chan struct{} // closed by Shutdown to end bind retries
	bridgeCounter      atomic.Uint64
	activeBridges      atomic.Int64
	updateMu           sync.RWMutex
	updatePending      bool
	updateDeferredAt   time.Time
	externalMu         sync.Mutex
	externalOpens      map[string][]string
	previewMu          sync.Mutex
	previews           map[string]*livePreview
	promiseMu          sync.Mutex
	browsers           *browser.Manager
	promises           map[string]*clipboardPromise
	promiseBridge      *filePromiseBridge
	testWebSocket      bool

	// servers is the Phase 3a discovery state and verify cache.
	servers serverRegistry

	// HostedSecretScanner and HostedAssistantFactory plug secret scanning and
	// the agent-based assistant into hosted servers. Nil uses the
	// process-wide hosted.RegisterSecretScanner/RegisterAssistantFactory.
	HostedSecretScanner    hosted.SecretScanner
	HostedAssistantFactory hosted.AssistantFactory
	hostedMu               sync.Mutex
	hosted                 *hosted.Manager
	hostedCancel           context.CancelFunc
	// hostedHTTPClient overrides the client for package downloads (tests).
	hostedHTTPClient *http.Client

	// autoApprovePairings lets in-process tests skip the authority decision;
	// production never sets it.
	autoApprovePairings   bool
	permissionState       *permissionsState
	permissionDemandState *permissionDemands
	csrfMu                sync.Mutex
	csrfToken             string
	loginMu               sync.Mutex
	loginStates           map[string]time.Time
	settingsAssetMu       sync.Mutex
	settingsAssetCache    map[string]settingsAsset
	settingsAssetOrigin   string
	presentationMu        sync.Mutex
	presentations         map[*presentationBridge]struct{}
	presentationClosed    bool
	chromiumRepairCancel  context.CancelFunc
	nativeListener        net.Listener
	nativeConns           map[net.Conn]struct{}
	nativeStartMu         sync.Mutex
	nativeRetryCancel     context.CancelFunc
	nativeHostStopped     bool
	nativeInstallMu       sync.Mutex
	nativeAskMu           sync.Mutex
	nativeAsks            map[string]*nativeAsk
	automation            nativeAutomation

	// Mesh plumbing (docs/mesh-network.md): the inbox socket and the router
	// port mapping run only inside a started agent (meshActive) that is
	// enrolled with remote access enabled.
	meshActive          bool
	meshMu              sync.Mutex
	meshTimingOverride  *meshTiming
	remoteSyncWake      chan struct{}
	inboxCancel         context.CancelFunc
	inboxKey            string
	inboxRevoked        bool
	inboxConnected      atomic.Bool
	portmapCancel       context.CancelFunc
	portmapDone         chan struct{}
	portmapClient       *portmap.Client
	portmapOptions      *portmap.Options
	portmapLocalPort    int // 0: meshICEPort; negative: any free port (tests)
	portmapBindFailedAt time.Time
	iceTransport        atomic.Pointer[iceMuxTransport]

	// Resumable sessions by id (resume.go) and the ICE server list Dyner
	// issued (ice_servers.go).
	resumeMu            sync.Mutex
	resumeSessions      map[string]*sessionSocket
	resumeGraceOverride time.Duration
	iceServersMu        sync.Mutex
	iceServersCache     iceServerCache
}

type protocolSocket interface {
	Read(context.Context) (websocket.MessageType, []byte, error)
	Write(context.Context, websocket.MessageType, []byte) error
	Close(websocket.StatusCode, string) error
}

type carrierCapabilities struct {
	reliableStreams   bool
	datagrams         bool
	rawBridgeStreams  bool
	filesystemStreams bool
	// fragments: replies larger than the peer's message limit are split into
	// DFRG frames, so a chunked file transfer can stay on the control channel
	// instead of opening a stream per chunk.
	fragments bool
	// portMapping is the advertised router mapping ({protocol, external}) a
	// WebRTC hello reply reports under transport.portMapping.
	portMapping map[string]any
	// resumable: a session on this carrier may outlive it (relay and WebRTC
	// carriers of Dyner-account environments).
	resumable bool
	// rejectReason is what a rejected hello reports, when the carrier has an
	// established text for it.
	rejectReason string
}

var connectionWriters sync.Map // map[protocolSocket]*sync.Mutex
var connectionE2EE sync.Map    // map[protocolSocket]relayCipher

type relayCipher struct{ tokenHash string }
type socketAuthentication struct {
	environment map[string]any
	// capabilities is the effective set: the authority's grant intersected
	// with the app manifest's declared permissions.
	capabilities []string
	// stored mirrors the persisted identity capabilities for revocation checks.
	stored []string
	// declared is the app's full manifest permission set.
	declared []string
	// connect is the approved HTTP connect allowlist per scheme.
	connect     map[string][]string
	keyID       string
	origin      string
	storeID     string
	appName     string
	development bool
	ok          bool
	// installedPWA: the browser reported that the app runs installed.
	installedPWA bool
	// scoped marks a socket authenticated through a shared identity (Phase
	// 2b). It may reach only targets (`host:port`), through the frame types
	// sharedScopeError allows.
	scoped  bool
	targets []string
	// subject is the Dyner user the carrier vouched for, when known.
	subject string
	// native marks a page socket of an installed native app; its host can
	// ask the user for a missing permission in the app's own window.
	native bool
	// serverAPIs are the APIs the app's `servers.connect` permission
	// declares (Phase 3a); serverProbePorts are its probe ports.
	serverAPIs       []ServerAPI
	serverProbePorts []int
}

func (auth socketAuthentication) allows(required string) bool {
	return socketAllows(auth.capabilities, required)
}

// Handler exposes the stable local remote-environment endpoint.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	if loopbackSharedAcrossApps {
		// Every app on the device can reach loopback, so the browser
		// carrier, settings API, and external-open endpoint stay off; apps
		// reach the agent through the app-private native socket instead.
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, map[string]any{"ok": true, "protocol": ProtocolVersion})
		})
		return mux
	}
	if s.testWebSocket {
		mux.HandleFunc(RemotePath, s.handleTestWebSocket)
	} else {
		mux.HandleFunc(RemotePath, s.handleLocalWebSocket)
	}
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "protocol": ProtocolVersion, "version": AgentVersion})
	})
	mux.HandleFunc("/.well-known/dynapp-direct-local", s.handleDirectLocalInfo)
	mux.HandleFunc("/external-open", s.handleExternalOpenHTTP)
	mux.HandleFunc("/v1/servers/announce", s.handleServersAnnounce)
	s.registerSettingsHandlers(mux)
	return mux
}

// testDevelopmentOrigin stands in for a browser Origin when the in-process
// test carrier dials without one. It is a loopback development origin, so it
// follows exactly the same handshake as a real browser.
const testDevelopmentOrigin = "http://localhost"

func (s *Server) handleLocalWebSocket(w http.ResponseWriter, r *http.Request) {
	s.serveLocalWebSocket(w, r, false)
}

func (s *Server) handleTestWebSocket(w http.ResponseWriter, r *http.Request) {
	s.serveLocalWebSocket(w, r, true)
}

// serveLocalWebSocket applies the transport checks (loopback Host, Origin
// allowlist), runs the direct-local challenge, and only then serves frames.
func (s *Server) serveLocalWebSocket(w http.ResponseWriter, r *http.Request, test bool) {
	if !loopbackHostHeader(r.Host) {
		http.Error(w, "the Shell agent only accepts loopback hosts", http.StatusForbidden)
		return
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" && test {
		origin = testDevelopmentOrigin
	}
	parsedOrigin, ok := parseOrigin(origin)
	if !ok || !s.originAllowed(origin) {
		http.Error(w, "origin is not allowed to connect to the Shell agent", http.StatusForbidden)
		return
	}
	origin = strings.ToLower(parsedOrigin.Scheme + "://" + parsedOrigin.Host)
	connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{parsedOrigin.Host}})
	if err != nil {
		return
	}
	defer connection.Close(websocket.StatusNormalClosure, "")
	connection.SetReadLimit(maxReadBytes + 512*1024)
	ctx := r.Context()
	auth, outcome := s.authenticateDirectLocal(ctx, connection, origin)
	switch outcome {
	case directLocalOK:
	case directLocalProbe, directLocalAborted:
		return
	case directLocalApprovalRequired:
		_ = connection.Close(closeApprovalRequired, "Open this app from Dyner to approve access")
		return
	case directLocalDeclined:
		_ = connection.Close(closePairingDeclined, "Pairing declined")
		return
	default:
		_ = connection.Close(closeIdentityRejected, "Browser identity rejected")
		return
	}
	if auth.installedPWA && !test {
		// Only loopback connections come from an install on this computer.
		go s.noteBrowserInstall(auth)
	}
	s.serveAuthenticatedSocket(ctx, connection, func(message) socketAuthentication { return auth }, carrierCapabilities{}, nil)
}

// ListenAndServe starts the agent on its configured loopback address.
func (s *Server) ListenAndServe() error {
	address := s.Address
	if address == "" {
		address = DefaultAddress
	}
	s.mu.Lock()
	if s.http != nil {
		s.mu.Unlock()
		return errors.New("shell agent is already running")
	}
	s.http = &http.Server{Addr: address, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second}
	httpServer := s.http
	config := s.Config
	s.meshActive = true
	var cliUpdateCtx context.Context
	if !testing.Testing() {
		cliUpdateCtx, s.cliUpdateCancel = context.WithCancel(context.Background())
	}
	s.mu.Unlock()
	// Bind before starting background work, so a port that cannot be had
	// fails (or, with RetryBind, waits) before anything else runs.
	listener, err := s.listenTCP(address)
	if err != nil {
		if cliUpdateCtx != nil {
			s.cliUpdateCancel()
		}
		return err
	}
	go s.refreshInstalledApps(context.Background())
	if cliUpdateCtx != nil {
		s.startCLIUpdater(cliUpdateCtx)
	}
	// The loopback-only WebTransport listener is a browser carrier, which a
	// shared loopback cannot protect; an explicit LAN listener still runs.
	if config.LANEnabled && config.ListenerMode != ListenerOff && !(loopbackSharedAcrossApps && config.ListenerMode == ListenerLocal) {
		closeLAN, err := s.startLAN(config)
		if err != nil && !s.RetryBind {
			_ = listener.Close()
			return err
		}
		if err != nil {
			log.Printf("DynApp Shell agent: cannot start the LAN listener on %s yet (%v); serving loopback and retrying", config.LANAddress, err)
			go s.retryLANStart()
		} else {
			s.mu.Lock()
			s.lanClose = closeLAN
			s.mu.Unlock()
		}
	}
	if config.relayTicketConfig().DeviceCredential != "" {
		if err := s.ensureListenerRegistration(context.Background()); err != nil {
			log.Printf("DynApp Shell agent: could not refresh this device with Dyner: %v", err)
		}
		// The account refresh above needs a live sign-in; this report does
		// not, so Dyner learns what an updated agent offers either way.
		if err := s.reportListener(context.Background(), false); err != nil {
			log.Printf("DynApp Shell agent: could not report this device to Dyner: %v", err)
		}
	}
	s.startIdentitySync()
	s.startHostedServers()
	// No idle relay socket: a browser that cannot reach this machine directly
	// asks Dyner for one, and the sync loop below opens it on demand.
	s.startSelfUpdater()
	go s.updateNativeHostBinary()
	s.startChromiumDesktopRepair()
	s.startNativeHost()
	hydrateExecutablePath()
	if managedNodeAvailable(s.StateDir) {
		prependPathDir(managedNodeBinDir(s.StateDir))
	}
	return httpServer.Serve(listener)
}

func (s *Server) startRelay() {
	s.mu.Lock()
	if s.relayCancel != nil {
		s.mu.Unlock()
		return
	}
	config := s.Config.relayTicketConfig()
	if !config.RelayEnabled || config.DeviceCredential == "" {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.relayCancel = cancel
	s.mu.Unlock()
	go s.runRelay(ctx, config)
}

func (s *Server) stopRelay() {
	s.mu.Lock()
	cancel := s.relayCancel
	s.relayCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// stopICE cancels direct attempts independently of identity synchronization.
// Disabling a relay environment must also close its in-flight peer sessions.
func (s *Server) stopICE() {
	s.mu.Lock()
	cancel := s.iceCancel
	s.iceCancel = nil
	s.iceContext = nil
	s.mu.Unlock()
	s.iceMu.Lock()
	s.iceGeneration++
	s.activeICESessions = nil
	s.iceMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Server) startIdentitySync() {
	s.reconcileMesh()
	s.mu.Lock()
	config := s.Config.relayTicketConfig()
	canEnroll := s.AccountToken != "" && config.DynerBaseURL != "" && config.resolvedListenerMode() != ListenerOff
	if s.identitySyncCancel != nil || (config.DeviceCredential == "" && !canEnroll) {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.identitySyncCancel = cancel
	s.mu.Unlock()
	s.syncBrowserIdentitiesOnce(ctx)
	go s.syncBrowserIdentities(ctx)
}

func (s *Server) restartLAN() error {
	s.mu.Lock()
	closeLAN := s.lanClose
	s.lanClose = nil
	config := s.Config
	s.mu.Unlock()
	if closeLAN != nil {
		_ = closeLAN()
	}
	if !config.LANEnabled || config.ListenerMode == ListenerOff {
		return nil
	}
	started, err := s.startLAN(config)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.lanClose = started
	s.mu.Unlock()
	return nil
}

func (s *Server) syncBrowserIdentities(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.remoteSyncInterval()):
			s.syncBrowserIdentitiesOnce(ctx)
		case <-s.syncWake():
			s.syncBrowserIdentitiesOnce(ctx)
		}
	}
}

func (s *Server) syncBrowserIdentitiesOnce(ctx context.Context) {
	s.mu.Lock()
	config := s.Config.relayTicketConfig()
	s.mu.Unlock()
	if config.DeviceCredential == "" {
		// The agent may have started before sign-in or while Dyner was
		// unavailable. Use the same sync loop to finish enrollment.
		if err := s.ensureListenerRegistration(ctx); err != nil {
			return
		}
		s.mu.Lock()
		config = s.Config.relayTicketConfig()
		s.mu.Unlock()
		if config.DeviceCredential == "" {
			return
		}
	}
	state, err := SyncRemoteEnvironmentState(ctx, nil, config)
	if err != nil {
		var httpError dynerHTTPError
		if !errors.As(err, &httpError) || (httpError.StatusCode != http.StatusUnauthorized && httpError.StatusCode != http.StatusNotFound && httpError.StatusCode != http.StatusGone) {
			return
		}
		state.BrowserIdentities = nil
	}
	s.mu.Lock()
	s.Config.BrowserIdentities = mergeSyncedIdentities(s.Config.BrowserIdentities, state.BrowserIdentities, s.Config.RevokedBrowserKeys)
	disableInternet := false
	if err == nil && state.InternetAccessEnabled != nil && s.Config.relayTicketConfig().DeviceCredential == config.DeviceCredential {
		disableInternet = s.Config.RelayEnabled && !*state.InternetAccessEnabled
		s.Config.RelayEnabled = *state.InternetAccessEnabled
	}
	snapshot := s.Config
	s.mu.Unlock()
	_ = SaveConfig(s.StateDir, snapshot)
	if disableInternet {
		s.stopRelay()
		s.stopICE()
		s.endResumableSessions()
	}
	if err == nil && snapshot.RelayEnabled {
		s.startPendingICESessions(ctx, snapshot.relayTicketConfig(), state.PendingICESessions)
		s.applyRelayRequest(state.RelayRequested)
	}
	if err == nil {
		s.applyAccountLANRequest(state.LANAccessEnabled)
	}
	if err == nil {
		s.noteRemoteSyncSucceeded()
	}
	s.reconcileMesh()
}

// relayIdleGrace keeps an activated relay socket alive a little past the
// request that opened it, so a browser still negotiating does not lose the
// carrier the moment Dyner stops reporting the request.
const relayIdleGrace = 90 * time.Second

// applyRelayRequest opens the relay when a browser has asked for it and closes
// it again once nobody is asking and no session has used it recently.
func (s *Server) applyRelayRequest(requested bool) {
	now := time.Now()
	s.mu.Lock()
	if requested {
		s.relayWantedAt = now
	}
	running := s.relayCancel != nil
	wantedAt := s.relayWantedAt
	activityAt := s.relayActivityAt
	s.mu.Unlock()
	if requested {
		s.startRelay()
		return
	}
	if !running {
		return
	}
	if now.Sub(wantedAt) < relayIdleGrace || now.Sub(activityAt) < relayIdleGrace {
		return
	}
	s.stopRelay()
}

// noteRelayActivity marks the relay socket as carrying a live session so an
// expiring request cannot close a connection that is in use.
func (s *Server) noteRelayActivity() {
	s.mu.Lock()
	s.relayActivityAt = time.Now()
	s.mu.Unlock()
}

// Shutdown stops a running service host cleanly.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	httpServer := s.http
	relayCancel := s.relayCancel
	iceCancel := s.iceCancel
	identitySyncCancel := s.identitySyncCancel
	selfUpdateCancel := s.selfUpdateCancel
	cliUpdateCancel := s.cliUpdateCancel
	chromiumRepairCancel := s.chromiumRepairCancel
	lanClose := s.lanClose
	s.mu.Unlock()
	s.stopBindRetries()
	if relayCancel != nil {
		relayCancel()
	}
	if iceCancel != nil {
		iceCancel()
	}
	s.endResumableSessions()
	if identitySyncCancel != nil {
		identitySyncCancel()
	}
	if selfUpdateCancel != nil {
		selfUpdateCancel()
	}
	if cliUpdateCancel != nil {
		cliUpdateCancel()
	}
	if chromiumRepairCancel != nil {
		chromiumRepairCancel()
	}
	if lanClose != nil {
		_ = lanClose()
	}
	s.stopHostedServers()
	s.stopMesh()
	s.stopNativeHost()
	s.closeLivePreviews()
	s.closePresentations()
	s.closeBrowsers()
	if httpServer == nil {
		return nil
	}
	return httpServer.Shutdown(ctx)
}

// ActiveBridges reports the number of TCP, UDP, and RDP bridges currently
// owned by the agent. An update waits for this to reach zero because those
// connections live inside the process, then proceeds anyway after
// DefaultMaxBridgeUpdateDelay.
func (s *Server) ActiveBridges() int {
	count := s.activeBridges.Load()
	if count < 0 {
		return 0
	}
	return int(count)
}

func (s *Server) lockBridgeOpen() (func(), bool) {
	s.updateMu.RLock()
	if s.updatePending {
		s.updateMu.RUnlock()
		return nil, false
	}
	return s.updateMu.RUnlock, true
}

func (s *Server) beginUpdate() bool {
	return s.tryBeginUpdate(false)
}

func (s *Server) tryBeginUpdate(ignoreActiveBridges bool) bool {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	if s.updatePending || (!ignoreActiveBridges && s.activeBridges.Load() != 0) {
		return false
	}
	s.updatePending = true
	return true
}

func (s *Server) cancelUpdate() {
	s.updateMu.Lock()
	s.updatePending = false
	s.updateMu.Unlock()
}

func (s *Server) bridgeDeferralDeadline(limit time.Duration) time.Time {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	if s.updateDeferredAt.IsZero() {
		s.updateDeferredAt = time.Now()
	}
	return s.updateDeferredAt.Add(limit)
}

type message struct {
	Type string `json:"type"`
	// UserAction marks a frame the runtime sent right after a click, key
	// press or drop; a missing permission may then be asked for at once.
	UserAction bool            `json:"userAction,omitempty"`
	ID         string          `json:"id,omitempty"`
	Protocol   json.RawMessage `json:"protocol,omitempty"`
	Local      bool            `json:"local,omitempty"`
	TokenHash  string          `json:"tokenHash,omitempty"`
	Token      string          `json:"token,omitempty"`
	// KeyID and App let a relay hello name the browser identity and app so
	// the agent can intersect the synced grant with the manifest.
	KeyID string          `json:"keyId,omitempty"`
	App   *directLocalApp `json:"app,omitempty"`
	// Fragments marks a browser that reassembles oversized WebRTC messages.
	Fragments      bool `json:"fragments,omitempty"`
	NativeUDPBatch bool `json:"nativeUDPBatch,omitempty"`
	// BinaryReply asks for an http.request reply as a binary frame: the
	// result header as JSON and the response body as raw bytes, instead of a
	// JSON string or base64. Clients that omit it keep the JSON reply.
	BinaryReply bool `json:"binaryReply,omitempty"`
	// AcceptEncoding lists body encodings the client can decode for a
	// binaryReply ("gzip"). The agent compresses large compressible bodies
	// and names the encoding in the result's bodyEncoding.
	AcceptEncoding []string `json:"acceptEncoding,omitempty"`
	// Session asks for a resumable session or resumes one (hello only).
	Session      json.RawMessage `json:"session,omitempty"`
	Method       string          `json:"method,omitempty"`
	Service      string          `json:"service,omitempty"`
	AppID        string          `json:"appId,omitempty"`
	SessionID    string          `json:"sessionId,omitempty"`
	Args         []any           `json:"args,omitempty"`
	File         string          `json:"file,omitempty"`
	Command      string          `json:"command,omitempty"`
	Cwd          string          `json:"cwd,omitempty"`
	Action       string          `json:"action,omitempty"`
	Stream       bool            `json:"stream,omitempty"`
	Stdin        string          `json:"stdin,omitempty"`
	Mode         string          `json:"mode,omitempty"`
	Cols         int             `json:"cols,omitempty"`
	Rows         int             `json:"rows,omitempty"`
	Term         string          `json:"term,omitempty"`
	Env          map[string]any  `json:"env,omitempty"`
	ProcessID    string          `json:"processId,omitempty"`
	Data         string          `json:"data,omitempty"`
	Signal       string          `json:"signal,omitempty"`
	BridgeID     string          `json:"bridgeId,omitempty"`
	Kind         string          `json:"kind,omitempty"`
	ProtocolName string          `json:"-"`
	Target       struct {
		Host      string `json:"host"`
		Port      int    `json:"port"`
		LocalPort int    `json:"localPort,omitempty"`
	} `json:"target,omitempty"`
	// auth is the authenticated socket the frame arrived on. Handlers use it
	// for capability crossovers and the HTTP connect allowlist.
	auth *socketAuthentication
}

// allows reports whether the frame's socket holds a capability. Frames built
// outside a socket (direct handler calls) have no socket and are trusted.
func (m message) allows(required string) bool {
	if m.auth == nil {
		return true
	}
	return m.auth.allows(required)
}

func (s *Server) serveAuthenticatedSocket(ctx context.Context, carrierSocket protocolSocket, authenticate func(message) socketAuthentication, carrier carrierCapabilities, channels <-chan protocolSocket) {
	connectionWriters.Store(carrierSocket, &sync.Mutex{})
	defer connectionWriters.Delete(carrierSocket)
	rejected := carrier.rejectReason
	if rejected == "" {
		rejected = "Authentication required"
	}
	_, data, err := carrierSocket.Read(ctx)
	if err != nil {
		return
	}
	var hello message
	if err := json.Unmarshal(data, &hello); err != nil {
		closeCarrier(carrierSocket, ctx, websocket.StatusPolicyViolation, rejected)
		return
	}
	negotiatedProtocol := protocolNumber(hello.Protocol)
	authentication := authenticate(hello)
	if hello.Type != "hello" || (negotiatedProtocol != LegacyProtocolVersion && negotiatedProtocol != ProtocolVersion) || !authentication.ok {
		closeCarrier(carrierSocket, ctx, websocket.StatusPolicyViolation, rejected)
		return
	}
	authentication = s.applySharedScope(authentication)
	requested := parseHelloSession(hello.Session)
	if requested != nil && requested.Resume != "" {
		s.resumeSession(ctx, carrierSocket, requested, negotiatedProtocol, authentication, carrier)
		return
	}
	// The session state below binds to connection: the carrier itself, or a
	// sessionSocket that outlives it.
	connection := carrierSocket
	carrierCtx := ctx
	var session *sessionSocket
	if requested != nil && requested.Resumable && carrier.resumable && negotiatedProtocol == ProtocolVersion && authentication.keyID != "" {
		if session, err = s.newSessionSocket(ctx, authentication); err == nil {
			connection, ctx = session, session.ctx
			carrier = resumableCarrierFeatures(carrier)
			connectionWriters.Store(connection, &sync.Mutex{})
			defer connectionWriters.Delete(connection)
			defer session.end(websocket.StatusNormalClosure, "")
		} else {
			session = nil
		}
	}
	bridges := newBridgeSet(&s.activeBridges)
	defer bridges.closeAll()
	serverSockets := newServerWebSockets()
	defer serverSockets.closeAll()
	processes := proc.NewSet(processSender(connection, ctx), ctx)
	defer processes.CloseAll()
	var presentation *presentationBridge
	defer func() {
		if presentation != nil {
			presentation.close()
		}
	}()
	agents := newAgentService(s, connection)
	defer agents.closeAll()
	if authentication.keyID != "" {
		defer s.trackLiveSocket(connection, &authentication)()
	}
	if channels != nil && session == nil {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case channel, ok := <-channels:
					if !ok {
						return
					}
					go s.handleReliableChannel(ctx, channel, bridges, authentication)
				}
			}
		}()
	}
	if session != nil {
		// Datagrams follow whichever carrier is attached.
		go s.handleBridgeDatagrams(ctx, session, bridges)
	} else if datagrams, ok := connection.(interface {
		ReceiveDatagram(context.Context) ([]byte, error)
	}); ok && carrier.datagrams {
		go s.handleBridgeDatagrams(ctx, datagrams, bridges)
	}
	helloReply := map[string]any{
		"type": "hello", "ok": true, "protocol": negotiatedProtocol,
		"serverId":     "go-shell-agent",
		"environment":  authentication.environment,
		"capabilities": authentication.capabilities,
		"features":     protocolFeatures(negotiatedProtocol, carrier),
	}
	if carrier.portMapping != nil {
		helloReply["transport"] = map[string]any{"portMapping": carrier.portMapping}
	}
	if session != nil {
		helloReply["features"] = sessionFeatures(carrier)
		helloReply["session"] = map[string]any{"id": session.id, "token": session.token, "graceMs": session.grace.Milliseconds()}
	}
	if features, ok := helloReply["features"].(map[string]bool); ok && negotiatedProtocol == ProtocolVersion && authentication.storeID != "" && !authentication.scoped {
		// The agent, not the runtime, decides calls that need a declared but
		// ungranted permission: a native host asks in the app's window; a
		// browser app gets a pending Dyner request.
		if authentication.native {
			features["permissionPrompt"] = true
			if native, ok := connection.(*nativeFrameSocket); ok && native.batchUDP {
				features["nativeUDPBatch"] = true
			}
		} else if authentication.keyID != "" {
			features["permissionRequest"] = true
		}
	}
	if session != nil {
		if session.attach(carrierSocket, carrierCtx, carrier, 0, func(uint64) map[string]any { return helloReply }) != nil {
			return
		}
	} else if !send(connection, ctx, helloReply) {
		return
	}
	// Keep control frames responsive. Preserve filesystem and HTTP write
	// ordering, run a bounded number of HTTP reads at once, and bound
	// concurrent transfers and retained request bodies per logical connection.
	workCtx, stopWork := context.WithCancel(ctx)
	defer stopWork()
	files := orderedRequests(workCtx)
	httpCalls := orderedRequests(workCtx)
	httpReads := queuedRequests(workCtx, maxConcurrentHTTP)
	transfers := make(chan struct{}, 4)
	startTransfer := func(run func()) bool {
		select {
		case transfers <- struct{}{}:
			go func() { defer func() { <-transfers }(); run() }()
			return true
		default:
			return false
		}
	}
	for {
		messageType, data, err := connection.Read(ctx)
		if err != nil {
			return
		}
		var request message
		var body []byte
		if messageType == websocket.MessageBinary {
			request, body, err = decodeBinaryFrame(data)
		} else {
			err = json.Unmarshal(data, &request)
		}
		if err != nil {
			sendError(connection, ctx, "", "Remote message is invalid")
			continue
		}
		request.ProtocolName = protocolString(request.Protocol)
		if authentication.keyID != "" && !s.hasBrowserIdentity(authentication) {
			_ = connection.Close(closePairingDeclined, "Pairing revoked")
			return
		}
		// Per-socket app binding: frames may only name the app the socket was
		// paired for, and every keyed service uses the bound id.
		if authentication.storeID != "" {
			if !appIDMatches(authentication.storeID, request.AppID) {
				sendFrameError(connection, ctx, request, "Frame app id does not match the paired app")
				continue
			}
			request.AppID = authentication.storeID
		}
		request.auth = &authentication
		// A socket authenticated through a shared identity reaches only its
		// targets. This is the one dispatch check; the HTTP provider repeats
		// it for redirect hops.
		if denied := sharedScopeError(&authentication, request); denied != "" {
			sendFrameError(connection, ctx, request, denied)
			continue
		}
		switch request.Type {
		case "ping":
			send(connection, ctx, map[string]any{"type": "pong", "id": request.ID, "now": time.Now().UnixMilli()})
		case "fs":
			required := filesystemCapability(request.Method)
			if !s.ensureCapability(ctx, &authentication, required, request.UserAction) {
				sendRefusal(connection, ctx, "fs-error", request, s.refusal(&authentication, required, ""))
				continue
			}
			run := func() { s.handleFilesystem(connection, workCtx, request, body) }
			if request.Method == "move" {
				if !startTransfer(run) {
					sendError(connection, ctx, request.ID, "Too many active transfers")
				}
			} else if !files(len(data), run) {
				sendError(connection, ctx, request.ID, "Filesystem queue is full")
			}
		case "exec":
			required := "fs.execFile"
			if request.Command != "" {
				required = "fs.exec"
			}
			if !s.ensureCapability(ctx, &authentication, required, request.UserAction) {
				sendRefusal(connection, ctx, "exec-error", request, s.refusal(&authentication, required, ""))
				continue
			}
			s.handleExec(connection, ctx, processes, request)
		case "process":
			processes.Handle(processRequest(request))
		case "rpc":
			if required := s.rpcCapabilityFor(request); !s.ensureCapability(ctx, &authentication, required, request.UserAction) {
				rpcError(connection, ctx, request, s.refusal(&authentication, required, ""))
				continue
			}
			if request.Service == "tray" || request.Service == "globalShortcut" || request.Service == "screen" || request.Service == "dropTarget" {
				if presentation == nil {
					presentation, err = s.startPresentation(connection, ctx)
				}
				if err != nil {
					rpcError(connection, ctx, request, err)
					continue
				}
				result, callErr := presentation.call(ctx, request)
				if callErr != nil {
					rpcError(connection, ctx, request, callErr)
				} else {
					rpcResult(connection, ctx, request, result)
				}
				continue
			}
			if request.Service == "http" {
				// A later frame can refresh grants while this request is in flight.
				snapshot := authentication
				request.auth = &snapshot
				// Reads such as a page of thumbnails overlap; writes and
				// downloads keep their order.
				queue := httpCalls
				if isIdempotentHTTPRequest(request) {
					queue = httpReads
				}
				if !queue(len(data), func() { s.handleRPC(connection, workCtx, agents, request, body) }) {
					rpcError(connection, ctx, request, errors.New("HTTP queue is full"))
				}
				continue
			}
			if request.Service == "servers" && isServerWebSocketMethod(request.Method) {
				// A later frame can refresh grants while a dial is in flight.
				snapshot := authentication
				request.auth = &snapshot
				s.handleServerWebSocketRPC(connection, ctx, serverSockets, request)
				continue
			}
			s.handleRPC(connection, ctx, agents, request, body)
		case "net":
			if !socketAllows(authentication.capabilities, "net."+request.ProtocolName+".connect") && !socketAllows(authentication.capabilities, "net.protocol."+request.ProtocolName) && !s.ensureCapability(ctx, &authentication, networkCapability(request.ProtocolName), request.UserAction) {
				sendRefusal(connection, ctx, "fs-error", request, s.refusal(&authentication, networkCapability(request.ProtocolName), ""))
				continue
			}
			s.handleNetwork(connection, ctx, bridges, request, body)
		case "net-data":
			s.handleNetwork(connection, ctx, bridges, message{Action: "data", BridgeID: request.BridgeID}, body)
		case "net-close":
			s.handleNetwork(connection, ctx, bridges, message{Action: "close", BridgeID: request.BridgeID}, nil)
		case "channel":
			if request.Action != "bind" || request.Kind != "datagram" || protocolNumber(request.Protocol) != ProtocolVersion || !bridges.bindDatagrams(request.BridgeID) {
				sendError(connection, ctx, request.ID, "Remote datagram channel is invalid")
			} else if request.ID != "" {
				send(connection, ctx, map[string]any{"type": "channel-result", "id": request.ID, "bridgeId": request.BridgeID})
			}
		default:
			sendError(connection, ctx, request.ID, "Unknown remote request")
		}
	}
}

// fsRemoteExcluded lists filesystem capabilities the umbrella `fs.remote`
// permission never implies: they run programs or open files in other apps.
var fsRemoteExcluded = map[string]bool{"fs.exec": true, "fs.execFile": true, "fs.execTerminal": true, "fs.openPath": true, "fs.openWith": true}

func socketAllows(allowed []string, required string) bool {
	if required == "" {
		return true
	}
	if allowed == nil {
		return false
	}
	for _, value := range allowed {
		if value == required {
			return true
		}
		if value == "fs.remote" && strings.HasPrefix(required, "fs.") && !fsRemoteExcluded[required] {
			return true
		}
	}
	return false
}

func sendFrameError(c protocolSocket, ctx context.Context, request message, text string) {
	switch request.Type {
	case "exec":
		send(c, ctx, map[string]any{"type": "exec-error", "id": request.ID, "error": text})
	case "rpc":
		rpcError(c, ctx, request, errors.New(text))
	case "net":
		send(c, ctx, map[string]any{"type": "net-error", "id": request.ID, "error": text})
	default:
		sendError(c, ctx, request.ID, text)
	}
}

// networkCapability names the permission a `net` frame needs for error text.
func networkCapability(protocol string) string {
	switch protocol {
	case "browser":
		return browserSessionPermission
	case "tcp", "udp":
		return "net." + protocol + ".connect"
	}
	return "net.protocol." + protocol
}

func truncateText(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "…"
}

func sameCapabilitySet(left, right []string) bool {
	normalize := func(values []string) []string {
		seen := map[string]struct{}{}
		out := make([]string, 0, len(values))
		for _, value := range values {
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			out = append(out, value)
		}
		sort.Strings(out)
		return out
	}
	return slices.Equal(normalize(left), normalize(right))
}
func filesystemCapability(method string) string {
	switch method {
	case "readChunkBinary":
		return "fs.readChunk"
	case "writeChunkBinary":
		return "fs.writeChunk"
	case "packZip", "prepareTreeBundle":
		return "fs.pack"
	case "expandTreeBundle":
		return "fs.copy"
	case "openWithOptions":
		return "fs.openWith"
	case "watchSnapshot":
		return "fs.watch"
	}
	return "fs." + method
}

// rpcCapabilityFor is rpcCapability, except that an HTTP request to a
// recently verified server the app may reach through servers.connect needs
// no net.protocol grant (Phase 3a "HTTP to servers").
func (s *Server) rpcCapabilityFor(request message) string {
	if request.Service == "http" && request.Method == "request" {
		if parsed, err := url.Parse(stringValue(objectArg(request.Args, 0)["url"])); err == nil {
			if _, ok := s.serverHTTPTarget(request.auth, parsed); ok {
				return ""
			}
		}
	}
	return rpcCapability(request)
}

func rpcCapability(request message) string {
	switch request.Service {
	case "screen":
		return "screen.capture"
	case "tray":
		return "tray.manage"
	case "globalShortcut":
		return "globalShortcut"
	case "agent":
		return "agent.session"
	case "calendar":
		return "calendar.read"
	case "fileSearch":
		return "search.files"
	case "secrets":
		return "secrets.manage"
	case "ftp", "sftp":
		return "net.protocol." + request.Service
	case "sessions":
		return "sessions.manage"
	case "system":
		if request.Method == "terminate" {
			return "system.processes.terminate"
		}
		return "system.ports.read"
	case "http":
		if parsed, err := url.Parse(stringValue(objectArg(request.Args, 0)["url"])); err == nil {
			return "net.protocol." + parsed.Scheme
		}
		return "net.protocol.https"
	case "associations":
		return "fileAssociations.manage"
	case "fileImport":
		return "file.import"
	case "clipboard":
		if request.Method == "readText" || request.Method == "readImage" || request.Method == "readFiles" {
			return "clipboard.read"
		}
		return "clipboard.write"
	case "drag":
		return "drag.files"
	case "dropTarget":
		return "drop.files"
	case "externalOpen":
		return "externalOpen.files"
	case "apps":
		if request.Method == "publish" {
			return "apps.publish"
		}
		return "apps.manage"
	case "lan":
		return "remoteEnv.manage"
	case "permissions":
		return permissionsManage
	case "permissionRequest":
		// Any app may ask for its own declared permissions; the user decides.
		return ""
	case "servers":
		return serversRPCCapability(request)
	case "hostedServers":
		return hostedServersPermission
	default:
		return request.Service
	}
}

func capabilities() []string {
	result := []string{
		"fs.remote", "fs.exec", "fs.execFile", "fs.home", "fs.roots", "fs.list", "fs.stat", "fs.readText", "fs.writeText", "fs.readBase64", "fs.writeBase64", "fs.mkdir", "fs.copy", "fs.move", "fs.remove", "fs.dirSize", "fs.diskUsage", "fs.readChunk", "fs.writeChunk", "fs.trash", "fs.openPath", "fs.openWith", "fs.execTerminal", "fs.pack", "fs.watch",
		"net.tcp.connect", "net.udp.connect", "net.protocol.http", "net.protocol.https", "net.protocol.ftp", "net.protocol.sftp", "net.protocol.rdp", "agent.session", "calendar.read", "search.files", "secrets.manage", "sessions.manage", "system.ports.read", "system.processes.terminate", "fileAssociations.manage", "externalOpen.files", "file.import", "clipboard.read", "clipboard.write", "apps.manage", "apps.publish", "servers.connect", "servers.manage",
	}
	if browser.Supported() {
		result = append(result, browserSessionPermission)
	}
	if runtime.GOOS == "darwin" {
		result = append(result, "drag.files")
	}
	if presentationSupported() {
		result = append(result, "tray.manage", "globalShortcut")
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			result = append(result, "drop.files")
		}
	}
	if screenCaptureSupported() {
		result = append(result, "screen.capture")
	}
	return result
}

func send(c protocolSocket, ctx context.Context, value any) bool {
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	if cipherState, ok := connectionE2EE.Load(c); ok {
		data, err = sealRemoteFrame(cipherState.(relayCipher).tokenHash, data)
		if err != nil {
			return false
		}
	}
	writer, _ := connectionWriters.LoadOrStore(c, &sync.Mutex{})
	writer.(*sync.Mutex).Lock()
	defer writer.(*sync.Mutex).Unlock()
	return c.Write(ctx, websocket.MessageText, data) == nil
}

// DFB1 is the shared DynApp binary-frame envelope. Keeping it byte-for-byte
// compatible avoids base64 expansion for large PWA file transfers.
func sendBinary(c protocolSocket, ctx context.Context, header any, body []byte) bool {
	headerJSON, err := json.Marshal(header)
	if err != nil || len(headerJSON) > 512*1024 {
		return false
	}
	frame := make([]byte, 8+len(headerJSON)+len(body))
	copy(frame[:4], []byte("DFB1"))
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(headerJSON)))
	copy(frame[8:], headerJSON)
	copy(frame[8+len(headerJSON):], body)
	if cipherState, ok := connectionE2EE.Load(c); ok {
		var err error
		frame, err = sealRemoteFrame(cipherState.(relayCipher).tokenHash, frame)
		if err != nil {
			return false
		}
		// E2EE envelopes are JSON records even when their protected payload is
		// a DFB1 binary frame.
		writer, _ := connectionWriters.LoadOrStore(c, &sync.Mutex{})
		writer.(*sync.Mutex).Lock()
		defer writer.(*sync.Mutex).Unlock()
		return c.Write(ctx, websocket.MessageText, frame) == nil
	}
	writer, _ := connectionWriters.LoadOrStore(c, &sync.Mutex{})
	writer.(*sync.Mutex).Lock()
	defer writer.(*sync.Mutex).Unlock()
	if native, ok := c.(*nativeFrameSocket); ok && native.batchUDP {
		fields, _ := header.(map[string]any)
		bridgeID, _ := fields["bridgeId"].(string)
		if fields["type"] == "net-data" && strings.HasPrefix(bridgeID, "udp_") {
			return native.queueUDP(ctx, frame) == nil
		}
	}
	return c.Write(ctx, websocket.MessageBinary, frame) == nil
}

const remoteE2EEContext = "dynapp-remote-e2ee-v1"

func remoteKeyID(tokenHash string) string {
	sum := sha256.Sum256([]byte(remoteE2EEContext + ":id:" + tokenHash))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
func remoteTrafficKey(tokenHash string) []byte {
	sum := sha256.Sum256([]byte(remoteE2EEContext + ":key:" + tokenHash))
	return sum[:]
}
func sealRemoteFrame(tokenHash string, payload []byte) ([]byte, error) {
	block, err := aes.NewCipher(remoteTrafficKey(tokenHash))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, nonce, payload, nil)
	ciphertext, tag := sealed[:len(sealed)-gcm.Overhead()], sealed[len(sealed)-gcm.Overhead():]
	return json.Marshal(map[string]any{"type": "dynapp-e2ee", "version": 1, "nonce": base64.RawURLEncoding.EncodeToString(nonce), "ciphertext": base64.RawURLEncoding.EncodeToString(ciphertext), "tag": base64.RawURLEncoding.EncodeToString(tag)})
}
func openRemoteFrame(tokenHash string, wire []byte) ([]byte, error) {
	var envelope struct {
		Type                   string `json:"type"`
		Version                int    `json:"version"`
		Nonce, Ciphertext, Tag string
	}
	if err := json.Unmarshal(wire, &envelope); err != nil || envelope.Type != "dynapp-e2ee" || envelope.Version != 1 {
		return nil, errors.New("end-to-end encrypted remote frame is invalid")
	}
	nonce, err := base64.RawURLEncoding.DecodeString(envelope.Nonce)
	if err != nil {
		return nil, errors.New("end-to-end encrypted remote frame is invalid")
	}
	encoded, err := base64.RawURLEncoding.DecodeString(envelope.Ciphertext)
	if err != nil {
		return nil, errors.New("end-to-end encrypted remote frame is invalid")
	}
	tag, err := base64.RawURLEncoding.DecodeString(envelope.Tag)
	if err != nil {
		return nil, errors.New("end-to-end encrypted remote frame is invalid")
	}
	block, err := aes.NewCipher(remoteTrafficKey(tokenHash))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(nonce) != gcm.NonceSize() || len(tag) != gcm.Overhead() || len(encoded) == 0 {
		return nil, errors.New("end-to-end encrypted remote frame is invalid")
	}
	return gcm.Open(nil, nonce, append(encoded, tag...), nil)
}

func decodeBinaryFrame(frame []byte) (message, []byte, error) {
	if len(frame) < 8 || string(frame[:4]) != "DFB1" {
		return message{}, nil, errors.New("invalid binary frame")
	}
	headerLength := int(binary.BigEndian.Uint32(frame[4:8]))
	if headerLength < 1 || headerLength > len(frame)-8 {
		return message{}, nil, errors.New("invalid binary frame")
	}
	var header message
	if err := json.Unmarshal(frame[8:8+headerLength], &header); err != nil {
		return message{}, nil, err
	}
	return header, frame[8+headerLength:], nil
}

func protocolNumber(value json.RawMessage) int {
	var number int
	_ = json.Unmarshal(value, &number)
	return number
}

func protocolFeatures(version int, carriers ...carrierCapabilities) map[string]bool {
	if version < ProtocolVersion {
		return map[string]bool{}
	}
	// A loopback WebSocket has multiplexed logical bridge channels but no QUIC
	// reliable stream. The PWA therefore keeps bridge traffic in the shared
	// record socket, exactly as it does for relay WebSockets.
	carrier := carrierCapabilities{}
	if len(carriers) > 0 {
		carrier = carriers[0]
	}
	return map[string]bool{
		"httpBinaryBody":      true,
		"httpBinaryReply":     true,
		"httpReplyGzip":       true,
		"servers":             true,
		"serverWebSockets":    true,
		"hostedServers":       true,
		"browserSessions":     browser.Supported(),
		"multiplexedChannels": true,
		"reliableStreams":     carrier.reliableStreams,
		"datagrams":           carrier.datagrams,
		"rawBridgeStreams":    carrier.rawBridgeStreams,
		"filesystemStreams":   carrier.filesystemStreams,
		"fragments":           carrier.fragments,
	}
}
func protocolString(value json.RawMessage) string {
	var text string
	_ = json.Unmarshal(value, &text)
	return text
}

// sendRefusal sends a permission refusal as frameType with its structured
// fields (code, permission, askable) next to the usual error text.
func sendRefusal(c protocolSocket, ctx context.Context, frameType string, request message, refusal *permissionRequiredError) {
	frame := refusal.fields()
	frame["type"], frame["id"], frame["error"] = frameType, request.ID, refusal.Error()
	send(c, ctx, frame)
}

func sendError(c protocolSocket, ctx context.Context, id, text string) {
	send(c, ctx, map[string]any{"type": "fs-error", "id": id, "error": text})
}
func fsResult(c protocolSocket, ctx context.Context, id string, result any) {
	// A result the carrier refuses, such as a WebRTC message above the peer's
	// limit, used to be dropped silently and the browser waited out its
	// request timeout. Report it instead; the short error always fits.
	if !send(c, ctx, map[string]any{"type": "fs-result", "id": id, "result": result}) {
		sendError(c, ctx, id, "Remote filesystem response could not be delivered over this connection")
	}
}

func (s *Server) handleFilesystem(c protocolSocket, ctx context.Context, request message, body []byte) {
	if request.ID == "" {
		sendError(c, ctx, "", "Remote filesystem request is invalid")
		return
	}
	var reportMove func(fs.MoveProgress)
	if request.Method == "move" && boolArg(request.Args, 2) {
		reportMove = func(event fs.MoveProgress) {
			send(c, ctx, map[string]any{"type": "fs-progress", "id": request.ID, "event": event})
		}
	}
	result, err := fs.CallForTransport(request.Method, request.Args, body, reportMove)
	if err != nil {
		sendError(c, ctx, request.ID, err.Error())
		return
	}
	if read, ok := result.(fs.BinaryRead); ok {
		if request.Method == "readChunkBinary" {
			read.Metadata["binary"] = true
		}
		sendBinary(c, ctx, map[string]any{"type": "fs-result", "id": request.ID, "result": read.Metadata}, read.Data)
		return
	}
	fsResult(c, ctx, request.ID, result)
}

func (s *Server) handleFilesystemChannel(ctx context.Context, channel protocolSocket, bind message, authentication socketAuthentication) {
	kind, data, err := channel.Read(ctx)
	if err != nil {
		return
	}
	var request message
	var body []byte
	if kind == websocket.MessageBinary {
		request, body, err = decodeBinaryFrame(data)
	} else {
		err = json.Unmarshal(data, &request)
	}
	if err != nil || request.Type != "fs" || request.ID == "" || request.ID != bind.ID ||
		(request.Method != "readChunk" && request.Method != "readChunkBinary" && request.Method != "writeChunk" && request.Method != "writeChunkBinary") {
		sendError(channel, ctx, bind.ID, "Remote filesystem stream is invalid")
		return
	}
	if authentication.scoped {
		sendError(channel, ctx, request.ID, errNotShared)
		return
	}
	if !s.ensureCapability(ctx, &authentication, filesystemCapability(request.Method), request.UserAction) {
		sendRefusal(channel, ctx, "fs-error", request, s.refusal(&authentication, filesystemCapability(request.Method), ""))
		return
	}
	if authentication.storeID != "" {
		if !appIDMatches(authentication.storeID, request.AppID) {
			sendError(channel, ctx, request.ID, "Frame app id does not match the paired app")
			return
		}
		request.AppID = authentication.storeID
	}
	request.auth = &authentication
	s.handleFilesystem(channel, ctx, request, body)
}

func (s *Server) handleExec(c protocolSocket, ctx context.Context, processes *proc.Set, request message) {
	if strings.TrimSpace(request.Command) != "" {
		if runtime.GOOS == "windows" {
			request.File, request.Args = "cmd.exe", []any{"/d", "/s", "/c", request.Command}
		} else if runtime.GOOS == "android" {
			request.File, request.Args = "/system/bin/sh", []any{"-c", request.Command}
		} else {
			request.File, request.Args = "/bin/sh", []any{"-c", request.Command}
		}
	}
	if request.ID == "" || strings.TrimSpace(request.File) == "" || len(request.File) > proc.MaxArgumentBytes || len(request.Command) > proc.MaxArgumentBytes || len(request.Cwd) > proc.MaxArgumentBytes || len(request.Args) > proc.MaxArgs {
		send(c, ctx, map[string]any{"type": "exec-error", "id": request.ID, "error": "Executable request is invalid"})
		return
	}
	args := make([]string, len(request.Args))
	for i, value := range request.Args {
		text, ok := value.(string)
		if !ok || len(text) > proc.MaxArgumentBytes {
			send(c, ctx, map[string]any{"type": "exec-error", "id": request.ID, "error": "Executable request is invalid"})
			return
		}
		args[i] = text
	}
	if request.Stream {
		processes.Start(processRequest(request), args)
		return
	}
	execContext, cancel := context.WithTimeout(ctx, proc.MaxDuration)
	defer cancel()
	command := exec.CommandContext(execContext, request.File, args...)
	proc.ConfigureBackground(command)
	if request.Cwd != "" {
		command.Dir = request.Cwd
	}
	if err := proc.ApplyEnv(command, request.Env); err != nil {
		send(c, ctx, map[string]any{"type": "exec-error", "id": request.ID, "error": err.Error()})
		return
	}
	var stdout, stderr proc.BoundedBuffer
	stdout.Limit, stderr.Limit = proc.MaxOutputBytes, proc.MaxOutputBytes
	command.Stdout = &stdout
	command.Stderr = &stderr
	send(c, ctx, map[string]any{"type": "exec-start", "id": request.ID})
	err := command.Run()
	if stdout.Len() > 0 {
		send(c, ctx, map[string]any{"type": "exec-output", "id": request.ID, "stream": "stdout", "data": stdout.String()})
	}
	if stderr.Len() > 0 {
		send(c, ctx, map[string]any{"type": "exec-output", "id": request.ID, "stream": "stderr", "data": stderr.String()})
	}
	code := 0
	if execContext.Err() == context.DeadlineExceeded {
		send(c, ctx, map[string]any{"type": "exec-error", "id": request.ID, "error": "Remote command timed out"})
		return
	}
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
		} else {
			send(c, ctx, map[string]any{"type": "exec-error", "id": request.ID, "error": err.Error()})
			return
		}
	}
	send(c, ctx, map[string]any{"type": "exec-exit", "id": request.ID, "code": code, "signal": nil})
}
