// Package hosted runs hosted DynApp servers: open JavaScript or WebAssembly server packages
// from the Dyner store, executed by the agent in a QuickJS or Wasm sandbox
// and exposed as Phase 3a DynApp-aware servers on a loopback port.
//
// The contract lives in the dynapp repository (docs/mesh-network.md, phase
// 3b "Hosted DynApp servers").
package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server statuses.
const (
	StatusRunning    = "running"
	StatusStopped    = "stopped"
	StatusStarting   = "starting"
	StatusRestarting = "restarting"
	StatusCrashed    = "crashed"
	StatusInstalling = "installing"
)

const (
	defaultPortLow  = 9100
	defaultPortHigh = 9199
	crashWindow     = 60 * time.Second
	crashLimit      = 5
)

// Options configures a Manager.
type Options struct {
	// StateDir is the agent state directory; installs live under
	// StateDir/hosted-servers/<owner>/<app>.
	StateDir string
	// DynerBaseURL returns the Dyner origin used for downloads and as the
	// token issuer (default https://dynapp.io).
	DynerBaseURL func() string
	// AccountToken optionally returns a Dyner bearer token, sent only to the
	// Dyner origin (private packages).
	AccountToken func() string
	// HTTPClient downloads packages; NetClient serves host.net.request.
	HTTPClient *http.Client
	NetClient  *http.Client
	// JWKSClient fetches the issuer's keys (tests).
	JWKSClient *http.Client
	// SecretScanner and AssistantFactory default to the process-wide
	// registrations (RegisterSecretScanner, RegisterAssistantFactory).
	SecretScanner    SecretScanner
	AssistantFactory AssistantFactory
	// OnRunning is called after a server starts listening; OnStopped after
	// it stops. Both run on their own goroutine.
	OnRunning func(storeID string, port int)
	OnStopped func(storeID string, port int)
	// Logf writes to the agent log.
	Logf func(format string, args ...any)
	// PortLow and PortHigh bound the loopback ports (default 9100–9199).
	PortLow, PortHigh int
	// CallBudget overrides the 10 s JS budget per call (tests).
	CallBudget time.Duration
	// SlowCall, when positive, logs a warning for every sandbox call that
	// takes at least this long (wall time, host ops included).
	SlowCall time.Duration
	// AgentVersion is reported by each server's /health.
	AgentVersion string
	// LANAddresses lists the LAN addresses the agent serves, for
	// server.http listeners with lan: true (nil or empty = loopback only).
	// It is called again periodically as addresses change.
	LANAddresses func() []net.IP
}

// Entry is one hosted server as `hostedServers.list` reports it.
type Entry struct {
	StoreID    string `json:"storeId"`
	Name       string `json:"name"`
	Version    string `json:"version"`
	RevisionID string `json:"revisionId"`
	InstanceID string `json:"instanceId"`
	Port       int    `json:"port"`
	// PublicPort is the server.http listener's port (0 without one).
	PublicPort    int    `json:"publicPort,omitempty"`
	SettingsPanel bool   `json:"settingsPanel,omitempty"`
	Status        string `json:"status"`
	Enabled       bool   `json:"enabled"`
	AutoUpdate    bool   `json:"autoUpdate"`
	StartedAt     int64  `json:"startedAt"`
	LastError     string `json:"lastError"`
	Provides      []API  `json:"provides"`
	Icon          string `json:"icon"`
}

// StatusInfo is the `hostedServers.status` result.
type StatusInfo struct {
	Entry
	MemoryBytes int64 `json:"memoryBytes,omitempty"`
	Requests    int64 `json:"requests"`
	Errors      int64 `json:"errors"`
	Assistant   struct {
		Active bool `json:"active"`
	} `json:"assistant"`
}

// Running names a running server for the agent's discovery registry.
type Running struct {
	StoreID    string
	Port       int
	InstanceID string
}

// installRecord is install.json.
type installRecord struct {
	StoreID    string         `json:"storeId"`
	RevisionID string         `json:"revisionId"`
	Version    string         `json:"version"`
	Manifest   map[string]any `json:"manifest"`
	Enabled    bool           `json:"enabled"`
	// AutoUpdate is nil on installs made before the setting existed; nil
	// means on, so they update automatically like new installs.
	AutoUpdate         *bool  `json:"autoUpdate,omitempty"`
	InstalledAt        int64  `json:"installedAt"`
	UpdatedAt          int64  `json:"updatedAt"`
	Port               int    `json:"port"`
	InstanceID         string `json:"instanceId,omitempty"`
	EntrySHA256        string `json:"entrySha256,omitempty"`
	InstallHookPending bool   `json:"installHookPending,omitempty"`
	// AssetSHA256 maps each server.assets archive to its digest.
	AssetSHA256 map[string]string `json:"assetSha256,omitempty"`
	// PublicPort is the stable fallback port of the server.http listener,
	// used when http.port is busy.
	PublicPort int `json:"publicPort,omitempty"`
}

// Manager owns every hosted server on this machine.
type Manager struct {
	opts Options

	mu      sync.Mutex
	servers map[string]*server
	// ports reserved by installs in progress.
	reserved map[int]string
	// codeCache is the on-disk compiled-code cache shared by all installs
	// (wasm_cache.go), or "" when disabled.
	codeCache string
	closed    bool
	started   bool

	uploadMu sync.Mutex
	uploads  map[string]*snapshotUpload // snapshot_transfer.go
}

// NewManager returns a manager; call Start to load and autostart installs.
func NewManager(opts Options) *Manager {
	if opts.PortLow == 0 {
		opts.PortLow = defaultPortLow
	}
	if opts.PortHigh == 0 {
		opts.PortHigh = defaultPortHigh
	}
	m := &Manager{opts: opts, servers: map[string]*server{}, reserved: map[int]string{}}
	if opts.StateDir != "" {
		if err := useSQLiteTempDir(filepath.Join(m.Root(), ".sqlite-tmp")); err != nil && opts.Logf != nil {
			opts.Logf("hosted: SQLite temp folder: %v", err)
		}
		m.codeCache = prepareWasmCacheDir(filepath.Join(m.Root(), ".wasm-cache"), wasmCacheKey(), opts.Logf)
	}
	return m
}

// Root is <stateDir>/hosted-servers.
func (m *Manager) Root() string { return filepath.Join(m.opts.StateDir, "hosted-servers") }

func (m *Manager) dynerBase() string {
	base := ""
	if m.opts.DynerBaseURL != nil {
		base = m.opts.DynerBaseURL()
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = "https://dynapp.io"
	}
	return base
}

func (m *Manager) accountToken() string {
	if m.opts.AccountToken == nil {
		return ""
	}
	return strings.TrimSpace(m.opts.AccountToken())
}

func (m *Manager) httpClient() *http.Client {
	if m.opts.HTTPClient != nil {
		return m.opts.HTTPClient
	}
	return &http.Client{Timeout: fetchTimeout}
}

func (m *Manager) scanner() SecretScanner {
	if m.opts.SecretScanner != nil {
		return m.opts.SecretScanner
	}
	return defaultScanner()
}

func (m *Manager) assistantFactory() AssistantFactory {
	if m.opts.AssistantFactory != nil {
		return m.opts.AssistantFactory
	}
	return defaultAssistantFactory()
}

func (m *Manager) logf(format string, args ...any) {
	if m.opts.Logf != nil {
		m.opts.Logf(format, args...)
	}
}

func (m *Manager) installDir(storeID string) string {
	owner, app, _ := strings.Cut(storeID, "/")
	return filepath.Join(m.Root(), owner, app)
}

// Start loads every install and starts the enabled ones in the background.
func (m *Manager) Start() {
	m.mu.Lock()
	if m.started || m.closed {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.mu.Unlock()
	owners, _ := os.ReadDir(m.Root())
	for _, owner := range owners {
		if !owner.IsDir() {
			continue
		}
		apps, _ := os.ReadDir(filepath.Join(m.Root(), owner.Name()))
		for _, app := range apps {
			storeID := owner.Name() + "/" + app.Name()
			if !app.IsDir() || !ValidStoreID(storeID) {
				continue
			}
			record, err := readInstallRecord(filepath.Join(m.installDir(storeID), "install.json"))
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					m.logf("hosted server %s: %v", storeID, err)
				}
				continue
			}
			s := m.newServer(storeID, record)
			m.mu.Lock()
			m.servers[storeID] = s
			m.mu.Unlock()
			if record.Enabled {
				go func() {
					if err := s.start(); err != nil {
						m.logf("hosted server %s did not start: %v", storeID, err)
					}
				}()
			}
		}
	}
}

// Close stops every server. The manager cannot be used afterwards.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	defer m.dropUploads(func(*snapshotUpload) bool { return true })
	servers := make([]*server, 0, len(m.servers))
	for _, s := range m.servers {
		servers = append(servers, s)
	}
	m.mu.Unlock()
	var group sync.WaitGroup
	for _, s := range servers {
		group.Add(1)
		go func(s *server) {
			defer group.Done()
			s.stop(StatusStopped, "")
			s.log.Close()
		}(s)
	}
	group.Wait()
}

func (m *Manager) get(storeID string) (*server, error) {
	if !ValidStoreID(storeID) {
		return nil, errors.New("storeId must be <owner>/<app>")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("hosted servers are shutting down")
	}
	s := m.servers[storeID]
	if s == nil {
		return nil, fmt.Errorf("%s is not installed", storeID)
	}
	return s, nil
}

// List returns every installed server, sorted by store id.
func (m *Manager) List() []Entry {
	m.mu.Lock()
	servers := make([]*server, 0, len(m.servers))
	for _, s := range m.servers {
		servers = append(servers, s)
	}
	m.mu.Unlock()
	result := make([]Entry, 0, len(servers))
	for _, s := range servers {
		result = append(result, s.entry())
	}
	sort.Slice(result, func(i, j int) bool { return result[i].StoreID < result[j].StoreID })
	return result
}

// RunningServers lists servers that are listening.
func (m *Manager) RunningServers() []Running {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Running
	for _, s := range m.servers {
		s.mu.Lock()
		if s.status == StatusRunning || s.status == StatusRestarting {
			result = append(result, Running{StoreID: s.storeID, Port: s.record.Port, InstanceID: s.record.InstanceID})
		}
		s.mu.Unlock()
	}
	sort.Slice(result, func(i, j int) bool { return result[i].StoreID < result[j].StoreID })
	return result
}

// Install downloads storeID's latest revision, installs it enabled and
// starts it.
func (m *Manager) Install(ctx context.Context, storeID string) (Entry, error) {
	return m.install(ctx, storeID, m.fetchRelease)
}

// install is Install with the release source as a parameter: Dyner
// (fetchRelease) or a local package directory (InstallLocal).
func (m *Manager) install(ctx context.Context, storeID string, source func(context.Context, string) (*release, error)) (Entry, error) {
	if !ValidStoreID(storeID) {
		return Entry{}, errors.New("storeId must be <owner>/<app>")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Entry{}, errors.New("hosted servers are shutting down")
	}
	if existing := m.servers[storeID]; existing != nil {
		m.mu.Unlock()
		return Entry{}, fmt.Errorf("%s is already installed; use update", storeID)
	}
	placeholder := m.newServer(storeID, installRecord{StoreID: storeID, Enabled: true})
	placeholder.status = StatusInstalling
	m.servers[storeID] = placeholder
	m.mu.Unlock()
	fail := func(err error) (Entry, error) {
		m.mu.Lock()
		if m.servers[storeID] == placeholder {
			delete(m.servers, storeID)
		}
		for port, owner := range m.reserved {
			if owner == storeID {
				delete(m.reserved, port)
			}
		}
		m.mu.Unlock()
		return Entry{}, err
	}
	release, err := source(ctx, storeID)
	if err != nil {
		return fail(err)
	}
	defer release.cleanup()
	dir := m.installDir(storeID)
	// A previous uninstall may have kept data/ and config.json; reuse its
	// port so the server keeps its address.
	port := 0
	publicPort := 0
	if previous, err := readInstallRecord(filepath.Join(dir, "install.json.kept")); err == nil {
		port, publicPort = previous.Port, previous.PublicPort
	}
	if port == 0 || !m.portFree(port, storeID) {
		if port, err = m.allocatePort(storeID); err != nil {
			return fail(err)
		}
	}
	now := time.Now().UnixMilli()
	record := installRecord{StoreID: storeID, RevisionID: release.RevisionID, Version: release.Version, Manifest: release.Manifest,
		Enabled: true, InstalledAt: now, UpdatedAt: now, Port: port, EntrySHA256: release.EntrySHA256, InstallHookPending: true, AssetSHA256: release.AssetSHA256, PublicPort: publicPort}
	if err := writeRelease(dir, record, release); err != nil {
		return fail(err)
	}
	_ = os.Remove(filepath.Join(dir, "install.json.kept"))
	m.mu.Lock()
	delete(m.reserved, port)
	m.mu.Unlock()
	placeholder.mu.Lock()
	placeholder.record = record
	placeholder.pkg = release.Package
	placeholder.status = StatusStopped
	placeholder.mu.Unlock()
	placeholder.log.Addf("info", "installed %s %s (revision %s, entry sha256 %s from %s)", storeID, release.Version, release.RevisionID, release.EntrySHA256[:12], release.Source)
	if err := placeholder.start(); err != nil {
		return placeholder.entry(), err
	}
	return placeholder.entry(), nil
}

// Update installs the latest revision over an existing install, keeping
// data/, config.json, the port and the enabled flag.
func (m *Manager) Update(ctx context.Context, storeID string) (Entry, error) {
	return m.update(ctx, storeID, false)
}
func (m *Manager) update(ctx context.Context, storeID string, automatic bool) (Entry, error) {
	return m.updateFrom(ctx, storeID, automatic, m.fetchRelease)
}
func (m *Manager) updateFrom(ctx context.Context, storeID string, automatic bool, source func(context.Context, string) (*release, error)) (Entry, error) {
	s, err := m.get(storeID)
	if err != nil {
		return Entry{}, err
	}
	release, err := source(ctx, storeID)
	if err != nil {
		return s.entry(), err
	}
	defer release.cleanup()
	s.opMu.Lock()
	if automatic && !s.packageSpec().Server.covers(release.Package.Server) {
		s.opMu.Unlock()
		return s.entry(), errors.New("new permissions require a manual update")
	}
	wasRunning := s.isActive()
	s.opMu.Unlock()
	s.stop(StatusStopped, "")
	s.opMu.Lock()
	s.mu.Lock()
	record := s.record
	s.mu.Unlock()
	record.RevisionID, record.Version, record.Manifest = release.RevisionID, release.Version, release.Manifest
	record.UpdatedAt = time.Now().UnixMilli()
	record.EntrySHA256 = release.EntrySHA256
	record.AssetSHA256 = release.AssetSHA256
	record.InstallHookPending = true
	err = writeRelease(s.dir, record, release)
	if err == nil {
		s.mu.Lock()
		s.record, s.pkg = record, release.Package
		s.mu.Unlock()
		s.log.Addf("info", "updated to %s (revision %s)", release.Version, release.RevisionID)
	}
	s.opMu.Unlock()
	if err != nil {
		return s.entry(), err
	}
	if record.Enabled || wasRunning {
		if err := s.start(); err != nil {
			return s.entry(), err
		}
	}
	return s.entry(), nil
}

// Uninstall stops storeID and removes code/ and install.json. Unless
// keepData, it also removes data/, config.json and logs/.
func (m *Manager) Uninstall(storeID string, keepData bool) error {
	s, err := m.get(storeID)
	if err != nil {
		return err
	}
	s.stop(StatusStopped, "")
	s.opMu.Lock()
	defer s.opMu.Unlock()
	m.mu.Lock()
	if m.servers[storeID] == s {
		delete(m.servers, storeID)
	}
	m.mu.Unlock()
	s.log.Add("info", "uninstalled")
	s.log.Close()
	if keepData {
		s.mu.Lock()
		kept := installRecord{StoreID: storeID, Port: s.record.Port, InstanceID: s.record.InstanceID, PublicPort: s.record.PublicPort}
		s.mu.Unlock()
		if data, err := json.Marshal(kept); err == nil {
			_ = writeFileAtomic(filepath.Join(s.dir, "install.json.kept"), data, 0o600)
		}
		if err := os.RemoveAll(filepath.Join(s.dir, "code")); err != nil {
			return err
		}
		return removeIfExists(filepath.Join(s.dir, "install.json"))
	}
	if err := os.RemoveAll(s.dir); err != nil {
		return err
	}
	owner := filepath.Dir(s.dir)
	if entries, err := os.ReadDir(owner); err == nil && len(entries) == 0 {
		_ = os.Remove(owner)
	}
	return nil
}

// StartServer starts storeID (enabled or not, until the agent restarts).
func (m *Manager) StartServer(storeID string) (Entry, error) {
	s, err := m.get(storeID)
	if err != nil {
		return Entry{}, err
	}
	err = s.start()
	return s.entry(), err
}

// StopServer stops storeID.
func (m *Manager) StopServer(storeID string) (Entry, error) {
	s, err := m.get(storeID)
	if err != nil {
		return Entry{}, err
	}
	s.stop(StatusStopped, "")
	return s.entry(), nil
}

// RestartServer stops and starts storeID, clearing a crashed state.
func (m *Manager) RestartServer(storeID string) (Entry, error) {
	s, err := m.get(storeID)
	if err != nil {
		return Entry{}, err
	}
	s.stop(StatusStopped, "")
	err = s.start()
	return s.entry(), err
}

// SetEnabled persists the autostart flag and starts or stops the server.
func (m *Manager) SetEnabled(storeID string, enabled bool) (Entry, error) {
	s, err := m.get(storeID)
	if err != nil {
		return Entry{}, err
	}
	s.opMu.Lock()
	s.mu.Lock()
	s.record.Enabled = enabled
	record := s.record
	s.mu.Unlock()
	err = writeInstallRecord(filepath.Join(s.dir, "install.json"), record)
	s.opMu.Unlock()
	if err != nil {
		return s.entry(), err
	}
	if enabled {
		err = s.start()
	} else {
		s.stop(StatusStopped, "")
	}
	return s.entry(), err
}

// SetAutoUpdate persists whether storeID installs new published revisions
// on its own.
func (m *Manager) SetAutoUpdate(storeID string, enabled bool) (Entry, error) {
	s, err := m.get(storeID)
	if err != nil {
		return Entry{}, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	previous := s.record.AutoUpdate
	s.record.AutoUpdate = &enabled
	record := s.record
	s.mu.Unlock()
	if err := writeInstallRecord(filepath.Join(s.dir, "install.json"), record); err != nil {
		s.mu.Lock()
		s.record.AutoUpdate = previous
		s.mu.Unlock()
		return s.entry(), err
	}
	return s.entry(), nil
}

// AutoUpdateAll updates every server whose auto-update setting is on and
// whose installed revision is no longer Dyner's latest. It returns the store
// ids it updated. One server's failure is logged and does not stop the rest.
func (m *Manager) AutoUpdateAll(ctx context.Context) []string {
	m.mu.Lock()
	servers := make([]*server, 0, len(m.servers))
	if !m.closed {
		for _, s := range m.servers {
			servers = append(servers, s)
		}
	}
	m.mu.Unlock()
	sort.Slice(servers, func(i, j int) bool { return servers[i].storeID < servers[j].storeID })
	var updated []string
	for _, s := range servers {
		if ctx.Err() != nil {
			break
		}
		s.mu.Lock()
		auto, installed, status := autoUpdateOn(s.record), s.record.RevisionID, s.status
		s.mu.Unlock()
		if !auto || status == StatusInstalling {
			continue
		}
		latest, err := m.latestRevisionID(ctx, s.storeID)
		if err != nil {
			m.logf("hosted server %s: auto-update check failed: %v", s.storeID, err)
			continue
		}
		if latest == "" || latest == installed {
			continue
		}
		if _, err := m.update(ctx, s.storeID, true); err != nil {
			s.log.Addf("error", "automatic update failed: %v", err)
			m.logf("hosted server %s: automatic update failed: %v", s.storeID, err)
			continue
		}
		s.log.Add("info", "updated automatically")
		updated = append(updated, s.storeID)
	}
	return updated
}

func autoUpdateOn(record installRecord) bool {
	return record.AutoUpdate == nil || *record.AutoUpdate
}

// Logs returns log entries after seq.
func (m *Manager) Logs(storeID string, after int64, limit int) ([]LogEntry, int64, error) {
	s, err := m.get(storeID)
	if err != nil {
		return nil, 0, err
	}
	entries, next := s.log.Since(after, limit)
	return entries, next, nil
}

// GetConfig returns the schema, non-secret values and which secrets are set.
func (m *Manager) GetConfig(storeID string) (ConfigView, error) {
	s, err := m.get(storeID)
	if err != nil {
		return ConfigView{}, err
	}
	pkg := s.packageSpec()
	if pkg == nil {
		return ConfigView{}, errors.New("the server is still installing")
	}
	stored, err := readConfigFile(filepath.Join(s.dir, "config.json"))
	if err != nil {
		return ConfigView{}, err
	}
	return configView(pkg.Server.Config, stored), nil
}

// SetConfig validates and stores values, then restarts a running server.
func (m *Manager) SetConfig(storeID string, values map[string]any) (ConfigView, error) {
	s, err := m.get(storeID)
	if err != nil {
		return ConfigView{}, err
	}
	pkg := s.packageSpec()
	if pkg == nil {
		return ConfigView{}, errors.New("the server is still installing")
	}
	s.opMu.Lock()
	path := filepath.Join(s.dir, "config.json")
	stored, err := readConfigFile(path)
	if err == nil {
		stored, err = mergeConfig(pkg.Server.Config, stored, values)
	}
	if err == nil {
		err = writeConfigFile(path, stored)
	}
	active := s.isActive()
	s.opMu.Unlock()
	if err != nil {
		return ConfigView{}, err
	}
	s.log.Add("info", "configuration changed")
	if active {
		s.stop(StatusStopped, "")
		if err := s.start(); err != nil {
			return configView(pkg.Server.Config, stored), err
		}
	}
	return configView(pkg.Server.Config, stored), nil
}

// Status returns the entry plus runtime counters.
func (m *Manager) Status(storeID string) (StatusInfo, error) {
	s, err := m.get(storeID)
	if err != nil {
		return StatusInfo{}, err
	}
	return s.statusInfo(), nil
}

// ---- install files ----

func readInstallRecord(path string) (installRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return installRecord{}, err
	}
	var record installRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return installRecord{}, fmt.Errorf("%s is invalid: %w", filepath.Base(path), err)
	}
	return record, nil
}

func writeInstallRecord(path string, record installRecord) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

// writeRelease replaces code/ with the downloaded entry and writes
// install.json.
func writeRelease(dir string, record installRecord, release *release) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(dir, ".code-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	target := filepath.Join(staging, filepath.FromSlash(release.Package.Server.Entry))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(target, release.Entry, 0o600); err != nil {
		return err
	}
	for name, staged := range release.Assets {
		destination := filepath.Join(staging, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return err
		}
		if err := os.Rename(staged, destination); err != nil {
			return err
		}
	}
	code := filepath.Join(dir, "code")
	if err := os.RemoveAll(code); err != nil {
		return err
	}
	if err := os.Rename(staging, code); err != nil {
		return err
	}
	for _, sub := range []string{"data", "logs"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return err
		}
	}
	return writeInstallRecord(filepath.Join(dir, "install.json"), record)
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ---- ports ----

// portFree reports whether port is in range, unused by other installs and
// bindable on loopback.
func (m *Manager) portFree(port int, storeID string) bool {
	if port < m.opts.PortLow || port > m.opts.PortHigh {
		return false
	}
	m.mu.Lock()
	for id, s := range m.servers {
		if id == storeID {
			continue
		}
		s.mu.Lock()
		used := s.record.Port == port || s.record.PublicPort == port
		s.mu.Unlock()
		if used {
			m.mu.Unlock()
			return false
		}
	}
	if owner, ok := m.reserved[port]; ok && owner != storeID {
		m.mu.Unlock()
		return false
	}
	m.mu.Unlock()
	if m.portKeptByUninstall(port, storeID) {
		return false
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

// portKeptByUninstall reports whether an uninstall that kept its data still
// holds port, so a reinstall gets its address back.
func (m *Manager) portKeptByUninstall(port int, storeID string) bool {
	owners, _ := os.ReadDir(m.Root())
	for _, owner := range owners {
		apps, _ := os.ReadDir(filepath.Join(m.Root(), owner.Name()))
		for _, app := range apps {
			if owner.Name()+"/"+app.Name() == storeID {
				continue
			}
			if kept, err := readInstallRecord(filepath.Join(m.Root(), owner.Name(), app.Name(), "install.json.kept")); err == nil && (kept.Port == port || kept.PublicPort == port) {
				return true
			}
		}
	}
	return false
}

// allocatePort picks the first free port in range and reserves it until the
// install is written.
func (m *Manager) allocatePort(storeID string) (int, error) {
	for port := m.opts.PortLow; port <= m.opts.PortHigh; port++ {
		if !m.portFree(port, storeID) {
			continue
		}
		m.mu.Lock()
		if _, taken := m.reserved[port]; taken {
			m.mu.Unlock()
			continue
		}
		m.reserved[port] = storeID
		m.mu.Unlock()
		return port, nil
	}
	return 0, fmt.Errorf("no free port between %d and %d", m.opts.PortLow, m.opts.PortHigh)
}
