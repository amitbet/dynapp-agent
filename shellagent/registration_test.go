package shellagent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureListenerRegistrationCreatesDeviceCredential(t *testing.T) {
	var registered map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/remote-environments" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer user-token") {
			t.Fatal("missing user bearer token")
		}
		if err := json.NewDecoder(r.Body).Decode(&registered); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"environment":{"id":"env_created","name":"Amits-MacBook-Pro.local","transport":{"kind":"lan"}},"deviceCredential":"env_created.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789"}`))
	}))
	defer server.Close()
	agent := &Server{
		StateDir:     t.TempDir(),
		AccountToken: "user-token",
		Config: Config{
			DynerBaseURL: server.URL,
			ListenerMode: ListenerLocal,
			LANEnabled:   true,
			LANAddress:   "127.0.0.1:9011",
			ListenerName: "Amits-MacBook-Pro.local",
		},
	}
	if err := agent.ensureListenerRegistration(context.Background()); err != nil {
		t.Fatal(err)
	}
	if agent.Config.EnvironmentID != "env_created" || !strings.HasPrefix(agent.Config.DeviceCredential, "env_created.") {
		t.Fatalf("config = %#v", agent.Config)
	}
	if registered["name"] != "Amits-MacBook-Pro.local" {
		t.Fatalf("registered = %#v", registered)
	}
	transport, _ := registered["transport"].(map[string]any)
	if transport["kind"] != "lan" || transport["endpoint"] != "https://127.0.0.1:9011/dynapp-remote" {
		t.Fatalf("transport = %#v", transport)
	}
}

func TestEnsureListenerRegistrationRefreshesEndpoint(t *testing.T) {
	var updated map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/api/v1/remote-environments/env_existing" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&updated); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	agent := &Server{
		StateDir:     t.TempDir(),
		AccountToken: "user-token",
		Config: Config{
			DynerBaseURL:     server.URL,
			EnvironmentID:    "env_existing",
			DeviceCredential: "env_existing.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789",
			ListenerMode:     ListenerLocal,
			LANEnabled:       true,
			LANAddress:       "127.0.0.1:52971",
			ListenerName:     "This host",
		},
	}
	if err := agent.ensureListenerRegistration(context.Background()); err != nil {
		t.Fatal(err)
	}
	if updated["endpoint"] != "https://127.0.0.1:52971/dynapp-remote" {
		t.Fatalf("updated endpoint = %#v", updated["endpoint"])
	}
	transport, _ := updated["transport"].(map[string]any)
	if transport["endpoint"] != updated["endpoint"] {
		t.Fatalf("updated transport = %#v", transport)
	}
}

func TestEnsureListenerRegistrationMergesLegacyHostedEnvironment(t *testing.T) {
	var updated map[string]any
	var merged map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/remote-environments/env_lan":
			if err := json.NewDecoder(r.Body).Decode(&updated); err != nil {
				t.Fatal(err)
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/remote-environments/env_lan/merge":
			if err := json.NewDecoder(r.Body).Decode(&merged); err != nil {
				t.Fatal(err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"mergedEnvironmentId":"env_hosted"}`))
		default:
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	agent := &Server{
		StateDir:     t.TempDir(),
		AccountToken: "user-token",
		Config: Config{
			SchemaVersion:          ConfigSchemaVersion,
			DynerBaseURL:           server.URL,
			EnvironmentID:          "env_lan",
			DeviceCredential:       "env_lan.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789",
			HostedEnvironmentID:    "env_hosted",
			HostedDeviceCredential: "env_hosted.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789",
			RelayEnabled:           true,
			ListenerMode:           ListenerLocal,
			LANEnabled:             true,
			LANAddress:             "127.0.0.1:9011",
			ListenerName:           "This host",
		},
	}
	if err := agent.ensureListenerRegistration(context.Background()); err != nil {
		t.Fatal(err)
	}
	transport := updated["transport"].(map[string]any)
	relay := transport["relay"].(map[string]any)
	if relay["provider"] != "cloudflare" || relay["shellEnabled"] != true {
		t.Fatalf("relay option = %#v", relay)
	}
	if merged["sourceEnvironmentId"] != "env_hosted" || agent.Config.HostedEnvironmentID != "" || agent.Config.HostedDeviceCredential != "" {
		t.Fatalf("legacy hosted environment was not merged: request=%#v config=%#v", merged, agent.Config)
	}
}

func TestEnsureListenerRegistrationKeepsLegacyHostedEnvironmentWhenMergeIsUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/remote-environments/env_lan":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/remote-environments/env_lan/merge":
			http.NotFound(w, r)
		default:
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	agent := &Server{
		StateDir:     t.TempDir(),
		AccountToken: "user-token",
		Config: Config{
			SchemaVersion:          ConfigSchemaVersion,
			DynerBaseURL:           server.URL,
			EnvironmentID:          "env_lan",
			DeviceCredential:       "env_lan.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789",
			HostedEnvironmentID:    "env_hosted",
			HostedDeviceCredential: "env_hosted.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789",
			RelayEnabled:           true,
			ListenerMode:           ListenerLocal,
			LANEnabled:             true,
			LANAddress:             "127.0.0.1:9011",
			ListenerName:           "This host",
		},
	}
	if err := agent.ensureListenerRegistration(context.Background()); err == nil {
		t.Fatal("expected unsupported merge to be retried later")
	}
	if agent.Config.HostedEnvironmentID != "env_hosted" || agent.Config.HostedDeviceCredential == "" {
		t.Fatalf("legacy hosted environment was discarded: %#v", agent.Config)
	}
}

func TestDisablingLANKeepsInternetEnvironmentIdentity(t *testing.T) {
	var updated map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/api/v1/remote-environments/env_shared" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&updated); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	agent := &Server{
		StateDir:           t.TempDir(),
		AccountToken:       "user-token",
		identitySyncCancel: func() {},
		Config: Config{
			SchemaVersion:    ConfigSchemaVersion,
			DynerBaseURL:     server.URL,
			EnvironmentID:    "env_shared",
			DeviceCredential: "env_shared.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789",
			RelayEnabled:     true,
			ListenerMode:     ListenerLocal,
			LANEnabled:       true,
			LANAddress:       "127.0.0.1:9011",
			ListenerName:     "This host",
		},
	}
	if _, err := agent.setListener(ListenerOff, "This host"); err != nil {
		t.Fatal(err)
	}
	transport := updated["transport"].(map[string]any)
	if transport["kind"] != "relay" || transport["shellEnabled"] != true {
		t.Fatalf("transport = %#v", transport)
	}
	if agent.Config.EnvironmentID != "env_shared" || agent.Config.DeviceCredential == "" {
		t.Fatalf("Internet identity was cleared: %#v", agent.Config)
	}
}

func TestLoadDynerAccountToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(`{"schemaVersion":1,"token":"secret-token","account":{"user":{"email":"amit@example.test"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	token, err := LoadDynerAccountToken(path)
	if err != nil || token != "secret-token" {
		t.Fatalf("token = %q, %v", token, err)
	}
}

func TestSettingsUIServesDynerPanels(t *testing.T) {
	if _, err := loadDynerContentFile("clientSettingsPanels.js"); err != nil {
		t.Skip("Dyner settings assets are not in this checkout")
	}
	agent := &Server{StateDir: t.TempDir(), Config: Config{ListenerMode: ListenerLocal, LANEnabled: true, LANAddress: "127.0.0.1:9011"}}
	server := httptest.NewServer(agent.Handler())
	defer server.Close()
	response, err := http.Get(server.URL + "/settings")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	panels, err := http.Get(server.URL + "/ui/clientSettingsPanels.js")
	if err != nil {
		t.Fatal(err)
	}
	defer panels.Body.Close()
	if panels.StatusCode != http.StatusOK {
		t.Fatalf("panels status = %d", panels.StatusCode)
	}
}

func TestEnsureListenerRegistrationReregistersWhenEnvironmentIsGone(t *testing.T) {
	var patched, created bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/remote-environments/env_stale":
			patched = true
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/remote-environments":
			created = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"environment":{"id":"env_fresh","name":"This host"},"deviceCredential":"env_fresh.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789"}`))
		default:
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	agent := &Server{
		StateDir:     t.TempDir(),
		AccountToken: "user-token",
		Config: Config{
			SchemaVersion:    ConfigSchemaVersion,
			DynerBaseURL:     server.URL,
			EnvironmentID:    "env_stale",
			DeviceCredential: "env_stale.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789",
			ListenerMode:     ListenerLocal,
			LANEnabled:       true,
			LANAddress:       "127.0.0.1:52972",
			ListenerName:     "This host",
		},
	}
	if err := agent.ensureListenerRegistration(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !patched || !created {
		t.Fatalf("patched = %v created = %v", patched, created)
	}
	if agent.Config.EnvironmentID != "env_fresh" || agent.Config.DeviceCredential == "" {
		t.Fatalf("config not refreshed: %#v", agent.Config.EnvironmentID)
	}
}

func TestAccountLANRequestSwitchesTheListenerAndReportsIt(t *testing.T) {
	probe, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	port := probe.LocalAddr().(*net.UDPAddr).Port
	_ = probe.Close()
	reports := make(chan map[string]any, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/api/v1/remote-environments/env_lan" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "DynApp-Device env_lan.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reports <- body
		writeJSON(w, map[string]any{"environment": map[string]any{"id": "env_lan"}})
	}))
	defer server.Close()
	agent := &Server{
		StateDir:           t.TempDir(),
		Address:            fmt.Sprintf("127.0.0.1:%d", port),
		identitySyncCancel: func() {},
		Config: Config{
			SchemaVersion:    ConfigSchemaVersion,
			DynerBaseURL:     server.URL,
			EnvironmentID:    "env_lan",
			DeviceCredential: "env_lan.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN0123456789",
			ListenerMode:     ListenerLocal,
			LANEnabled:       true,
			LANAddress:       fmt.Sprintf("127.0.0.1:%d", port),
			ListenerName:     "Office PC",
		},
	}
	t.Cleanup(func() {
		agent.mu.Lock()
		closeLAN := agent.lanClose
		agent.mu.Unlock()
		if closeLAN != nil {
			_ = closeLAN()
		}
	})

	// No account decision: nothing changes.
	agent.applyAccountLANRequest(nil)
	if agent.Config.resolvedListenerMode() != ListenerLocal {
		t.Fatalf("mode = %s without a request", agent.Config.resolvedListenerMode())
	}

	on := true
	agent.applyAccountLANRequest(&on)
	if agent.Config.resolvedListenerMode() != ListenerLAN {
		t.Fatalf("mode = %s after the account asked for LAN", agent.Config.resolvedListenerMode())
	}
	report := <-reports
	if _, decided := report["lanAccess"]; decided {
		t.Fatalf("a change the account asked for must not re-record the request: %v", report)
	}
	if endpoint, _ := report["endpoint"].(string); strings.Contains(endpoint, "127.0.0.1") || endpoint == "" {
		t.Fatalf("reported endpoint = %q, want the LAN address", endpoint)
	}
	if hashes, _ := report["serverCertificateHashes"].([]any); len(hashes) != 1 {
		t.Fatalf("certificate hashes = %v", report["serverCertificateHashes"])
	}
	// The device credential carries what this machine offers, so an expired
	// account sign-in cannot leave Dyner with an old list.
	offered, _ := report["capabilities"].([]any)
	if len(offered) != len(DefaultListenerCapabilities()) || !containsAny(offered, hostedServersPermission) {
		t.Fatalf("reported capabilities = %v, want the agent's full list", report["capabilities"])
	}

	// The same request again is a no-op.
	agent.applyAccountLANRequest(&on)
	select {
	case extra := <-reports:
		t.Fatalf("unexpected report %v", extra)
	default:
	}

	// Turned off on this computer: the report carries the decision.
	if _, err := agent.setListener(ListenerLocal, "Office PC"); err != nil {
		t.Fatal(err)
	}
	report = <-reports
	if report["lanAccess"] != false {
		t.Fatalf("a local change must record lanAccess=false: %v", report)
	}
	if endpoint, _ := report["endpoint"].(string); !strings.Contains(endpoint, "127.0.0.1") {
		t.Fatalf("reported endpoint = %q, want loopback", endpoint)
	}
}

func containsAny(values []any, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
