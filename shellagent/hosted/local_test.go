package hosted

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeLocalPackage lays out app.json and content/ like a built package.
func writeLocalPackage(t *testing.T, dir string, manifest map[string]any, source string) {
	t.Helper()
	data, _ := json.Marshal(manifest)
	if err := os.MkdirAll(filepath.Join(dir, "content"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"app.json": data, "content/server.js": []byte(source), "content/web.zip": webArchive(t)} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInstallLocal(t *testing.T) {
	media := t.TempDir()
	_ = os.WriteFile(filepath.Join(media, "a.txt"), []byte("hello"), 0o600)
	pkgDir := t.TempDir()
	manifest := publicManifest(0)
	manifest["updates"] = map[string]any{"storeId": "acme/media-server"}
	writeLocalPackage(t, pkgDir, manifest, publicSource)
	low, high := freePortRange(t, 4)
	state := t.TempDir()
	newManager := func() *Manager {
		m := NewManager(Options{StateDir: state, PortLow: low, PortHigh: high, CallBudget: time.Second, SlowCall: time.Nanosecond,
			DynerBaseURL: func() string { return "http://127.0.0.1:1" }})
		t.Cleanup(m.Close)
		return m
	}
	pkg, err := ReadLocalPackage(pkgDir)
	if err != nil || pkg.StoreID != "acme/media-server" {
		t.Fatalf("read: %v %+v", err, pkg)
	}
	m := newManager()
	entry, err := m.InstallLocal(context.Background(), pkg, map[string]any{"mediaFolders": []string{media}})
	if err != nil || entry.Status != StatusRunning || entry.PublicPort == 0 {
		t.Fatalf("install: %v %+v", err, entry)
	}
	public := fmt.Sprintf("http://127.0.0.1:%d", entry.PublicPort)
	if response, body := get(t, public+"/web/index.html", nil); response.StatusCode != 200 || string(body) != "<html>index</html>" {
		t.Fatalf("asset %d %q", response.StatusCode, body)
	}
	if response, body := get(t, public+"/roots", nil); response.StatusCode != 200 || !strings.Contains(string(body), filepath.Base(media)) {
		t.Fatalf("owner folder grant from config: %d %s", response.StatusCode, body)
	}
	logs, _, _ := m.Logs(pkg.StoreID, 0, 500)
	var sawInstall, sawSlow bool
	for _, entry := range logs {
		sawInstall = sawInstall || strings.Contains(entry.Message, "from local "+pkg.Dir)
		sawSlow = sawSlow || strings.HasPrefix(entry.Message, "slow call: handle GET /roots")
	}
	if !sawInstall || !sawSlow {
		t.Fatalf("logs lack the local install or slow-call lines: %+v", logs)
	}
	m.Close()

	// Owner-only config is validated against the schema.
	if _, err := newManager().InstallLocal(context.Background(), pkg, map[string]any{"nope": true}); err == nil {
		t.Fatal("unknown config key accepted")
	}

	// A new manager on the same state reinstalls over the install: same
	// ports, instance and config; data/ survives.
	_ = os.WriteFile(filepath.Join(state, "hosted-servers", "acme", "media-server", "data", "keep"), []byte("x"), 0o600)
	m2 := newManager()
	again, err := m2.InstallLocal(context.Background(), pkg, nil)
	if err != nil || again.Port != entry.Port || again.PublicPort != entry.PublicPort || again.InstanceID != entry.InstanceID {
		t.Fatalf("reinstall: %v %+v vs %+v", err, again, entry)
	}
	if _, err := os.Stat(filepath.Join(state, "hosted-servers", "acme", "media-server", "data", "keep")); err != nil {
		t.Fatal("data/ was not kept")
	}
	if response, body := get(t, fmt.Sprintf("http://127.0.0.1:%d/roots", again.PublicPort), nil); response.StatusCode != 200 || !strings.Contains(string(body), filepath.Base(media)) {
		t.Fatalf("config not kept: %s", body)
	}

	// Validation is the store's: a broken manifest is refused.
	bad := t.TempDir()
	broken := publicManifest(0)
	delete(broken["server"].(map[string]any), "entry")
	writeLocalPackage(t, bad, broken, publicSource)
	if _, err := ReadLocalPackage(bad); err == nil {
		t.Fatal("a manifest without server.entry was accepted")
	}
	// A missing asset archive fails the install.
	missing := t.TempDir()
	writeLocalPackage(t, missing, publicManifest(0), publicSource)
	_ = os.Remove(filepath.Join(missing, "content", "web.zip"))
	other, _ := ReadLocalPackage(missing)
	if other.StoreID != "local/notes-server" {
		t.Fatalf("fallback store id %q", other.StoreID)
	}
	if _, err := m2.InstallLocal(context.Background(), other, nil); err == nil || !strings.Contains(err.Error(), "web.zip") {
		t.Fatalf("missing asset: %v", err)
	}
}
