package shellagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testLibraryName = "libturbojpeg.test"

// useTestCompanionLibrary gives every platform a companion library name and
// skips the platform code-signature check.
func useTestCompanionLibrary(t *testing.T) {
	t.Helper()
	previousName, previousVerify := companionLibraryName, verifyDownloadedLibrary
	companionLibraryName = func() string { return testLibraryName }
	verifyDownloadedLibrary = func(string) error { return nil }
	t.Cleanup(func() {
		companionLibraryName = previousName
		verifyDownloadedLibrary = previousVerify
	})
}

type releaseFile struct {
	name string
	data []byte
	// signature overrides the detached signature (a tampered release).
	signature string
}

// serveRelease serves tag with each file plus its .sha256 and .sig sidecars.
func serveRelease(t *testing.T, tag string, sign func([]byte) string, files ...releaseFile) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/amitbet/dynapp-agent/releases/latest" || r.URL.Path == "/repos/amitbet/dynapp-agent/releases/tags/"+tag {
			release := githubRelease{TagName: tag}
			for _, file := range files {
				release.Assets = append(release.Assets,
					githubAsset{Name: file.name, BrowserURL: server.URL + "/file/" + file.name, Size: int64(len(file.data))},
					githubAsset{Name: file.name + ".sha256", BrowserURL: server.URL + "/sha/" + file.name, Size: 80},
					githubAsset{Name: file.name + ".sig", BrowserURL: server.URL + "/sig/" + file.name, Size: 88})
			}
			_ = json.NewEncoder(w).Encode(release)
			return
		}
		for _, file := range files {
			switch r.URL.Path {
			case "/file/" + file.name:
				_, _ = w.Write(file.data)
				return
			case "/sha/" + file.name:
				sum := sha256.Sum256(file.data)
				_, _ = fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), file.name)
				return
			case "/sig/" + file.name:
				signature := file.signature
				if signature == "" {
					signature = sign(file.data)
				}
				_, _ = fmt.Fprintln(w, signature)
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func testAgentAssetName(version string) string {
	name := fmt.Sprintf("dynapp-shell-agent-%s-%s-%s", version, runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

func TestCompanionLibraryAssetName(t *testing.T) {
	useTestCompanionLibrary(t)
	if got := companionLibraryAssetName("dynapp-shell-agent-1.2.3-windows-amd64.exe"); got != "dynapp-shell-agent-1.2.3-windows-amd64."+testLibraryName {
		t.Fatalf("windows asset = %q", got)
	}
	if got := companionLibraryAssetName("dynapp-shell-agent-1.2.3-darwin-arm64"); got != "dynapp-shell-agent-1.2.3-darwin-arm64."+testLibraryName {
		t.Fatalf("darwin asset = %q", got)
	}
	staged := filepath.Join("updates", "dynapp-shell-agent-1.2.3-linux-amd64")
	if got := StagedCompanionLibrary(staged); got != staged+"."+testLibraryName {
		t.Fatalf("staged library = %q", got)
	}
	companionLibraryName = func() string { return "" }
	if StagedCompanionLibrary(staged) != "" || companionLibraryAssetName("x") != "" {
		t.Fatal("a platform without a library must have no library asset")
	}
}

func TestSelfUpdateStagesAndVerifiesCompanionLibrary(t *testing.T) {
	useTestCompanionLibrary(t)
	sign := useTestReleaseKey(t)
	binary := testAgentAssetName("1.2.4")
	library := companionLibraryAssetName(binary)
	server := serveRelease(t, "v1.2.4", sign,
		releaseFile{name: binary, data: []byte("new agent")},
		releaseFile{name: library, data: []byte("new library")})
	var applied string
	agent := &Server{StateDir: t.TempDir(), SelfUpdate: SelfUpdateConfig{HTTPClient: server.Client()}}
	config := SelfUpdateConfig{Enabled: true, Repository: "amitbet/dynapp-agent", Version: "1.2.3", APIBaseURL: server.URL, HTTPClient: server.Client(),
		OnUpdate: func(_ context.Context, path, _ string) error {
			applied = path
			return nil
		}}
	agent.checkSelfUpdateWithVerifier(context.Background(), config, func(string) error { return nil })
	if applied == "" {
		t.Fatalf("update was not applied: %q", agent.lastUpdateError())
	}
	data, err := os.ReadFile(StagedCompanionLibrary(applied))
	if err != nil || string(data) != "new library" {
		t.Fatalf("staged library = %q, %v", data, err)
	}
}

func TestSelfUpdateRejectsTamperedCompanionLibrary(t *testing.T) {
	useTestCompanionLibrary(t)
	sign := useTestReleaseKey(t)
	binary := testAgentAssetName("1.2.4")
	library := companionLibraryAssetName(binary)
	server := serveRelease(t, "v1.2.4", sign,
		releaseFile{name: binary, data: []byte("new agent")},
		releaseFile{name: library, data: []byte("evil library"), signature: sign([]byte("new library"))})
	agent := &Server{StateDir: t.TempDir(), SelfUpdate: SelfUpdateConfig{HTTPClient: server.Client()}}
	config := SelfUpdateConfig{Enabled: true, Repository: "amitbet/dynapp-agent", Version: "1.2.3", APIBaseURL: server.URL, HTTPClient: server.Client(),
		OnUpdate: func(context.Context, string, string) error {
			t.Fatal("an update with a tampered library must not be applied")
			return nil
		}}
	agent.checkSelfUpdateWithVerifier(context.Background(), config, func(string) error { return nil })
	if !strings.Contains(agent.lastUpdateError(), "companion library") {
		t.Fatalf("update error = %q", agent.lastUpdateError())
	}
	if _, err := os.Stat(filepath.Join(agent.StateDir, "updates", library)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tampered library was staged: %v", err)
	}
}

func TestSelfUpdateWithoutCompanionLibraryDropsStaleStagedCopy(t *testing.T) {
	useTestCompanionLibrary(t)
	sign := useTestReleaseKey(t)
	binary := testAgentAssetName("1.2.4")
	server := serveRelease(t, "v1.2.4", sign, releaseFile{name: binary, data: []byte("new agent")})
	agent := &Server{StateDir: t.TempDir(), SelfUpdate: SelfUpdateConfig{HTTPClient: server.Client()}}
	stale := filepath.Join(agent.StateDir, "updates", companionLibraryAssetName(binary))
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	var applied string
	config := SelfUpdateConfig{Enabled: true, Repository: "amitbet/dynapp-agent", Version: "1.2.3", APIBaseURL: server.URL, HTTPClient: server.Client(),
		OnUpdate: func(_ context.Context, path, _ string) error {
			applied = path
			return nil
		}}
	agent.checkSelfUpdateWithVerifier(context.Background(), config, func(string) error { return nil })
	if applied == "" {
		t.Fatalf("update was not applied: %q", agent.lastUpdateError())
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale staged library kept: %v", err)
	}
}

func TestSelectAgentAssetsRequiresSignedCompanionLibrary(t *testing.T) {
	useTestCompanionLibrary(t)
	binary := testAgentAssetName("1.2.4")
	library := companionLibraryAssetName(binary)
	release := githubRelease{TagName: "v1.2.4", Assets: []githubAsset{
		{Name: binary, BrowserURL: "https://example.invalid/a", Size: 10},
		{Name: binary + ".sha256", BrowserURL: "https://example.invalid/b", Size: 80},
		{Name: binary + ".sig", BrowserURL: "https://example.invalid/c", Size: 88},
		{Name: library, BrowserURL: "https://example.invalid/d", Size: 10},
		{Name: library + ".sha256", BrowserURL: "https://example.invalid/e", Size: 80},
	}}
	if _, err := selectAgentAssets(release, release.TagName); err == nil {
		t.Fatal("a library without a signature must be rejected")
	}
	release.Assets = append(release.Assets, githubAsset{Name: library + ".sig", BrowserURL: "https://example.invalid/f", Size: 88})
	assets, err := selectAgentAssets(release, release.TagName)
	if err != nil || assets.Library.Name != library {
		t.Fatalf("assets = %+v, %v", assets, err)
	}
}

func TestInstallMissingCompanionLibrary(t *testing.T) {
	useTestCompanionLibrary(t)
	sign := useTestReleaseKey(t)
	binary := testAgentAssetName("1.2.3")
	library := companionLibraryAssetName(binary)
	server := serveRelease(t, "v1.2.3", sign,
		releaseFile{name: binary, data: []byte("agent")},
		releaseFile{name: library, data: []byte("library")})
	executable := filepath.Join(t.TempDir(), "dynapp-shell-agent")
	previous := agentExecutable
	agentExecutable = func() (string, error) { return executable, nil }
	t.Cleanup(func() { agentExecutable = previous })
	agent := &Server{StateDir: t.TempDir()}
	config := SelfUpdateConfig{Repository: "amitbet/dynapp-agent", Version: "1.2.3", APIBaseURL: server.URL, HTTPClient: server.Client()}
	agent.installMissingCompanionLibrary(context.Background(), config)
	target := filepath.Join(filepath.Dir(executable), testLibraryName)
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "library" {
		t.Fatalf("installed library = %q, %v", data, err)
	}
	// An installed library is left alone.
	if err := os.WriteFile(target, []byte("kept"), 0o755); err != nil {
		t.Fatal(err)
	}
	agent.installMissingCompanionLibrary(context.Background(), config)
	if data, _ := os.ReadFile(target); string(data) != "kept" {
		t.Fatalf("installed library replaced: %q", data)
	}
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(executable), ".*prepared*")); len(matches) != 0 {
		t.Fatalf("temporary files left: %v", matches)
	}
}

func TestInstallMissingCompanionLibraryRejectsBadSignature(t *testing.T) {
	useTestCompanionLibrary(t)
	sign := useTestReleaseKey(t)
	binary := testAgentAssetName("1.2.3")
	library := companionLibraryAssetName(binary)
	server := serveRelease(t, "v1.2.3", sign,
		releaseFile{name: binary, data: []byte("agent")},
		releaseFile{name: library, data: []byte("evil"), signature: sign([]byte("library"))})
	executable := filepath.Join(t.TempDir(), "dynapp-shell-agent")
	previous := agentExecutable
	agentExecutable = func() (string, error) { return executable, nil }
	t.Cleanup(func() { agentExecutable = previous })
	agent := &Server{StateDir: t.TempDir()}
	config := SelfUpdateConfig{Repository: "amitbet/dynapp-agent", Version: "1.2.3", APIBaseURL: server.URL, HTTPClient: server.Client()}
	agent.installMissingCompanionLibrary(context.Background(), config)
	if _, err := os.Stat(filepath.Join(filepath.Dir(executable), testLibraryName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverified library installed: %v", err)
	}
}
