package shellagent

import (
	"context"
	"errors"
	"log"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/hosted"
)

// Hosted DynApp servers (phase 3b): open JS server packages from the store,
// run by this agent in a QuickJS sandbox (package hosted). Each one is a
// Phase 3a DynApp-aware server on a loopback port, recorded in the servers
// registry with source "hosted".

const (
	hostedServersPermission = "servers.manage"
	hostedRefreshInterval   = 60 * time.Second
	hostedRPCTimeout        = 3 * time.Minute
	// Servers with auto-update on are checked a few minutes after start
	// (not at once, so a restart loop never hammers Dyner) and then every
	// few hours.
	hostedAutoUpdateDelay    = 3 * time.Minute
	hostedAutoUpdateInterval = 6 * time.Hour
)

// hostedServers returns the manager, creating it on first use.
func (s *Server) hostedServers() *hosted.Manager {
	s.hostedMu.Lock()
	defer s.hostedMu.Unlock()
	if s.hosted != nil {
		return s.hosted
	}
	stateDir := s.StateDir
	if stateDir == "" {
		if dir, err := DefaultStateDir(); err == nil {
			stateDir = dir
		}
	}
	scanner := s.HostedSecretScanner
	if scanner == nil {
		scanner = newBuiltinSecretScanner(func(level, msg string) { log.Printf("hosted secretscan %s: %s", level, msg) })
	}
	factory := s.HostedAssistantFactory
	if factory == nil {
		factory = builtinAssistantFactory
	}
	s.hosted = hosted.NewManager(hosted.Options{
		StateDir: stateDir,
		DynerBaseURL: func() string {
			s.mu.Lock()
			defer s.mu.Unlock()
			base := strings.TrimRight(strings.TrimSpace(s.Config.DynerBaseURL), "/")
			if base == "" {
				base = compiledDynerBaseURL
			}
			return base
		},
		AccountToken: func() string {
			token, _ := ResolveAccountToken(s.AccountToken, s.AccountAuthPath)
			return token
		},
		HTTPClient:       s.hostedHTTPClient,
		NetClient:        s.hostedHTTPClient,
		SecretScanner:    scanner,
		AssistantFactory: factory,
		OnRunning:        s.recordHostedServer,
		OnStopped:        s.forgetHostedServer,
		Logf:             log.Printf,
		AgentVersion:     AgentVersion,
		LANAddresses:     s.hostedLANAddresses,
	})
	return s.hosted
}

// hostedLANAddresses lists the LAN addresses a hosted server's public
// listener (server.http with lan: true) binds: the same per-address set
// the agent's LAN listener uses, and none unless LAN mode is on.
func (s *Server) hostedLANAddresses() []net.IP {
	s.mu.Lock()
	mode, address, running := s.Config.ListenerMode, s.Config.LANAddress, s.lanClose != nil
	s.mu.Unlock()
	// Exposure follows the agent's actual LAN listener, not just the
	// setting: a listener that failed to start or was stopped exposes
	// nothing.
	if mode != ListenerLAN || !running {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil
	}
	if wildcardHost(host) {
		return lanBindAddresses()
	}
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}
	}
	return nil
}

// startHostedServers loads installs, autostarts the enabled ones and keeps
// their registry entries fresh.
func (s *Server) startHostedServers() {
	if s.StateDir == "" && testing.Testing() {
		// Never autostart the real user's installs from a test agent.
		return
	}
	manager := s.hostedServers()
	manager.Start()
	ctx, cancel := context.WithCancel(context.Background())
	s.hostedMu.Lock()
	s.hostedCancel = cancel
	s.hostedMu.Unlock()
	go func() {
		timer := time.NewTimer(hostedAutoUpdateDelay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if updated := manager.AutoUpdateAll(ctx); len(updated) > 0 {
					log.Printf("hosted servers updated automatically: %s", strings.Join(updated, ", "))
				}
				timer.Reset(hostedAutoUpdateInterval)
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(hostedRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				for _, running := range manager.RunningServers() {
					s.recordHostedServer(running.StoreID, running.Port)
				}
			}
		}
	}()
}

func (s *Server) stopHostedServers() {
	s.hostedMu.Lock()
	manager, cancel := s.hosted, s.hostedCancel
	s.hostedCancel = nil
	s.hostedMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if manager != nil {
		manager.Close()
	}
}

// recordHostedServer verifies a hosted server at its loopback address (the
// same challenge an announcement gets) and records it with source "hosted".
func (s *Server) recordHostedServer(storeID string, port int) {
	address := targetKey("127.0.0.1", port)
	ctx, cancel := context.WithTimeout(context.Background(), serverVerifyTimeout)
	defer cancel()
	descriptor, err := s.servers.verifyAt(ctx, "http", address, "")
	if err != nil {
		log.Printf("hosted server %s could not be verified at %s: %v", storeID, address, err)
		return
	}
	s.servers.recordEntry(address, "http", "hosted", descriptor)
}

func (s *Server) forgetHostedServer(_ string, port int) {
	s.servers.removeEntriesAt(targetKey("127.0.0.1", port), "hosted")
}

// handleHostedServersRPC is service `hostedServers` (permission
// servers.manage). Scoped (shared) sockets never reach it: sharedScopeError
// refuses every service but http/servers.verify for them.
func (s *Server) handleHostedServersRPC(ctx context.Context, request message) (any, error) {
	if request.auth != nil && request.auth.scoped {
		return nil, errors.New(errNotShared)
	}
	manager := s.hostedServers()
	options := objectArg(request.Args, 0)
	storeID := strings.TrimSpace(stringValue(options["storeId"]))
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hostedRPCTimeout)
	defer cancel()
	switch request.Method {
	case "list":
		return map[string]any{"servers": manager.List()}, nil
	case "runtimeInfo":
		return manager.RuntimeInfo(), nil
	case "backup":
		return manager.Backup(storeID)
	case "snapshots":
		snapshots, err := manager.Snapshots(storeID)
		return map[string]any{"snapshots": snapshots, "folder": manager.SnapshotFolder(storeID)}, err
	case "readSnapshot":
		return manager.ReadSnapshot(storeID, stringValue(options["snapshotId"]), integer64(options["offset"]), integer64(options["length"]))
	case "deleteSnapshot":
		if err := manager.DeleteSnapshot(storeID, stringValue(options["snapshotId"])); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "beginSnapshotUpload":
		id, err := manager.BeginSnapshotUpload(storeID, integer64(options["size"]))
		return map[string]any{"uploadId": id}, err
	case "writeSnapshotUpload":
		received, err := manager.WriteSnapshotUpload(storeID, stringValue(options["uploadId"]), integer64(options["offset"]), stringValue(options["base64"]))
		return map[string]any{"received": received}, err
	case "finishSnapshotUpload":
		return manager.FinishSnapshotUpload(storeID, stringValue(options["uploadId"]))
	case "cancelSnapshotUpload":
		return map[string]any{"ok": true}, manager.CancelSnapshotUpload(storeID, stringValue(options["uploadId"]))
	case "restore":
		id := stringValue(options["snapshotId"])
		var review hosted.SettingsReview
		safety, err := manager.RestoreWithSettings(storeID, id, &review)
		return map[string]any{"previous": safety, "settings": review}, err
	case "install":
		return manager.Install(ctx, storeID)
	case "update":
		return manager.Update(ctx, storeID)
	case "uninstall":
		keepData := true
		if value, ok := options["keepData"].(bool); ok {
			keepData = value
		}
		if err := manager.Uninstall(storeID, keepData); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "start":
		return manager.StartServer(storeID)
	case "stop":
		return manager.StopServer(storeID)
	case "restart":
		return manager.RestartServer(storeID)
	case "setEnabled":
		enabled, ok := options["enabled"].(bool)
		if !ok {
			return nil, errors.New("enabled must be true or false")
		}
		return manager.SetEnabled(storeID, enabled)
	case "setAutoUpdate":
		enabled, ok := options["enabled"].(bool)
		if !ok {
			return nil, errors.New("enabled must be true or false")
		}
		return manager.SetAutoUpdate(storeID, enabled)
	case "logs":
		after := integer64(options["after"])
		limit := int(integer64(options["limit"]))
		entries, next, err := manager.Logs(storeID, after, limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"entries": entries, "next": next}, nil
	case "settingsPanel":
		return manager.SettingsPanel(storeID, stringValue(options["instanceId"]), options["submission"])
	case "getConfig":
		return manager.GetConfig(storeID)
	case "setConfig":
		values, ok := options["values"].(map[string]any)
		if !ok {
			return nil, errors.New("values must be an object")
		}
		return manager.SetConfig(storeID, values)
	case "status":
		return manager.Status(storeID)
	}
	return nil, errors.New("unsupported hostedServers method")
}
