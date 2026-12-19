package shellagent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// useTestReleaseKey swaps the embedded release public key for a fresh pair
// and returns a signer producing detached `.sig` payloads.
func useTestReleaseKey(t *testing.T) func(binary []byte) string {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	previous := releaseSigningPublicKey
	releaseSigningPublicKey = public
	t.Cleanup(func() { releaseSigningPublicKey = previous })
	return func(binary []byte) string {
		sum := sha256.Sum256(binary)
		return base64.StdEncoding.EncodeToString(ed25519.Sign(private, []byte(hex.EncodeToString(sum[:]))))
	}
}

type fakeRelease struct {
	server           *httptest.Server
	binaryName       string
	binary           []byte
	signature        string
	downloads        atomic.Int64
	incompleteLatest string
}

func newFakeRelease(t *testing.T, version string, binary []byte, sign func([]byte) string, withSignature bool) *fakeRelease {
	t.Helper()
	release := &fakeRelease{binary: binary}
	release.binaryName = fmt.Sprintf("dynapp-shell-agent-%s-%s-%s", version, runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		release.binaryName += ".exe"
	}
	release.signature = sign(binary)
	hash := sha256.Sum256(binary)
	release.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/amitbet/dynapp-agent/releases/latest", "/repos/amitbet/dynapp-agent/releases":
			assets := []githubAsset{
				{Name: release.binaryName, BrowserURL: release.server.URL + "/agent", Size: int64(len(binary))},
				{Name: release.binaryName + ".sha256", BrowserURL: release.server.URL + "/checksum", Size: 80},
			}
			if withSignature {
				assets = append(assets, githubAsset{Name: release.binaryName + ".sig", BrowserURL: release.server.URL + "/signature", Size: 88})
			}
			complete := githubRelease{TagName: "v" + version, Assets: assets}
			if r.URL.Path == "/repos/amitbet/dynapp-agent/releases" {
				_ = json.NewEncoder(w).Encode([]githubRelease{complete, {TagName: "v" + release.incompleteLatest}})
			} else if release.incompleteLatest != "" {
				_ = json.NewEncoder(w).Encode(githubRelease{TagName: "v" + release.incompleteLatest})
			} else {
				_ = json.NewEncoder(w).Encode(complete)
			}
		case "/agent":
			release.downloads.Add(1)
			_, _ = w.Write(binary)
		case "/checksum":
			_, _ = fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(hash[:]), release.binaryName)
		case "/signature":
			_, _ = fmt.Fprintf(w, "%s\n", release.signature)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(release.server.Close)
	return release
}

func (release *fakeRelease) config(current string, onUpdate func(context.Context, string, string) error) SelfUpdateConfig {
	return SelfUpdateConfig{
		Enabled: true, Repository: "amitbet/dynapp-agent", Version: current,
		APIBaseURL: release.server.URL, HTTPClient: release.server.Client(), OnUpdate: onUpdate,
	}
}

func TestNewerRelease(t *testing.T) {
	for _, test := range []struct {
		latest, current string
		want            bool
	}{
		{"v1.2.4", "1.2.3", true},
		{"1.3.0", "v1.2.99", true},
		{"1.2.3", "1.2.3", false},
		{"1.2.2", "1.2.3", false},
		{"latest", "1.2.3", false},
	} {
		if got := newerRelease(test.latest, test.current); got != test.want {
			t.Errorf("newerRelease(%q, %q) = %v, want %v", test.latest, test.current, got, test.want)
		}
	}
}

func TestCheckSelfUpdateStagesButDoesNotApplyWithActiveBridge(t *testing.T) {
	sign := useTestReleaseKey(t)
	release := newFakeRelease(t, "1.2.4", []byte("new shell agent"), sign, true)
	var applied atomic.Int64
	agent := &Server{StateDir: t.TempDir(), SelfUpdate: SelfUpdateConfig{HTTPClient: release.server.Client()}}
	bridges := newBridgeSet(&agent.activeBridges)
	client, remote := net.Pipe()
	defer client.Close()
	bridges.put("tcp_1", remote, nil)
	config := release.config("1.2.3", func(_ context.Context, _, _ string) error {
		applied.Add(1)
		return nil
	})
	agent.SelfUpdate = config
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.checkSelfUpdateWithVerifier(ctx, config, func(string) error { return nil })
	}()
	updates := waitForStagedUpdate(t, agent.StateDir, release.binaryName)
	if applied.Load() != 0 {
		t.Fatal("update applied while a bridge was still inside the 2h grace period")
	}
	if _, err := os.Stat(updates[0]); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("updater did not return after the wait was cancelled")
	}
	if applied.Load() != 0 {
		t.Fatal("update applied after cancelling the bridge wait")
	}
	_ = bridges.take("tcp_1").Close()
}

func TestCheckSelfUpdateAppliesAfterBridgeWaitLimit(t *testing.T) {
	sign := useTestReleaseKey(t)
	release := newFakeRelease(t, "1.2.4", []byte("new shell agent"), sign, true)
	var applied atomic.Int64
	agent := &Server{StateDir: t.TempDir()}
	bridges := newBridgeSet(&agent.activeBridges)
	client, remote := net.Pipe()
	defer client.Close()
	bridges.put("tcp_1", remote, nil)
	config := release.config("1.2.3", func(_ context.Context, _, _ string) error {
		applied.Add(1)
		return nil
	})
	config.MaxBridgeDelay = 100 * time.Millisecond
	agent.SelfUpdate = config
	agent.checkSelfUpdateWithVerifier(t.Context(), config, func(string) error { return nil })
	if applied.Load() != 1 {
		t.Fatalf("update callback count = %d, want 1 after the bridge wait limit", applied.Load())
	}
	_ = bridges.take("tcp_1").Close()
}

func TestCheckSelfUpdateAppliesWhenBridgeDeferralExpires(t *testing.T) {
	sign := useTestReleaseKey(t)
	release := newFakeRelease(t, "1.2.4", []byte("new shell agent"), sign, true)
	var applied atomic.Int64
	agent := &Server{
		StateDir:         t.TempDir(),
		updateDeferredAt: time.Now().Add(-DefaultMaxBridgeUpdateDelay),
	}
	bridges := newBridgeSet(&agent.activeBridges)
	client, remote := net.Pipe()
	defer client.Close()
	bridges.put("tcp_1", remote, nil)
	config := release.config("1.2.3", func(_ context.Context, _, _ string) error {
		applied.Add(1)
		return nil
	})
	agent.SelfUpdate = config
	agent.checkSelfUpdateWithVerifier(t.Context(), config, func(string) error { return nil })
	if applied.Load() != 1 {
		t.Fatalf("update callback count = %d, want 1 after a 2h bridge deferral", applied.Load())
	}
	_ = bridges.take("tcp_1").Close()
}

func TestCheckSelfUpdateAppliesWhenActiveBridgeCloses(t *testing.T) {
	sign := useTestReleaseKey(t)
	release := newFakeRelease(t, "1.2.4", []byte("new shell agent"), sign, true)
	var applied atomic.Int64
	agent := &Server{StateDir: t.TempDir()}
	bridges := newBridgeSet(&agent.activeBridges)
	client, remote := net.Pipe()
	defer client.Close()
	bridges.put("tcp_1", remote, nil)
	config := release.config("1.2.3", func(_ context.Context, _, _ string) error {
		applied.Add(1)
		return nil
	})
	config.MaxBridgeDelay = time.Second
	agent.SelfUpdate = config
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.checkSelfUpdateWithVerifier(t.Context(), config, func(string) error { return nil })
	}()
	_ = waitForStagedUpdate(t, agent.StateDir, release.binaryName)
	closedAt := time.Now()
	_ = bridges.take("tcp_1").Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("updater did not apply after the active bridge closed")
	}
	if applied.Load() != 1 {
		t.Fatalf("update callback count = %d, want 1 after the bridge closed", applied.Load())
	}
	if elapsed := time.Since(closedAt); elapsed > 500*time.Millisecond {
		t.Fatalf("update waited %s after the bridge closed", elapsed)
	}
}

func waitForStagedUpdate(t *testing.T, stateDir, binaryName string) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	pattern := filepath.Join(stateDir, "updates", binaryName)
	for time.Now().Before(deadline) {
		updates, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		if len(updates) == 1 {
			return updates
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("staged update %s did not appear", pattern)
	return nil
}

func TestSelfUpdateRequiresDetachedSignatureAsset(t *testing.T) {
	sign := useTestReleaseKey(t)
	release := newFakeRelease(t, "1.2.4", []byte("new shell agent"), sign, false)
	var applied atomic.Int64
	agent := &Server{StateDir: t.TempDir()}
	config := release.config("1.2.3", func(_ context.Context, _, _ string) error {
		applied.Add(1)
		return nil
	})
	agent.SelfUpdate = config
	agent.checkSelfUpdateWithVerifier(t.Context(), config, func(string) error { return nil })
	if applied.Load() != 0 || release.downloads.Load() != 0 {
		t.Fatalf("release without .sig was downloaded (%d) or applied (%d)", release.downloads.Load(), applied.Load())
	}
}

func TestSelfUpdateFallsBackWhenLatestHasNoPlatformAsset(t *testing.T) {
	sign := useTestReleaseKey(t)
	release := newFakeRelease(t, "0.1.148", []byte("previous signed shell agent"), sign, true)
	release.incompleteLatest = "0.1.149"
	for _, current := range []string{"0.1.146", "0.1.148"} {
		t.Run(current, func(t *testing.T) {
			var applied string
			config := release.config(current, func(_ context.Context, _, version string) error {
				applied = version
				return nil
			})
			agent := &Server{StateDir: t.TempDir(), SelfUpdate: config}
			agent.checkSelfUpdateWithVerifier(t.Context(), config, func(string) error { return nil })
			want := ""
			if current == "0.1.146" {
				want = "0.1.148"
			}
			if applied != want {
				t.Fatalf("applied %q, want %q", applied, want)
			}
		})
	}
}

func TestSelfUpdateRejectsInvalidSignature(t *testing.T) {
	sign := useTestReleaseKey(t)
	release := newFakeRelease(t, "1.2.4", []byte("new shell agent"), sign, true)
	// A signature produced by a different key over the same digest.
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	sum := sha256.Sum256(release.binary)
	release.signature = base64.StdEncoding.EncodeToString(ed25519.Sign(other, []byte(hex.EncodeToString(sum[:]))))
	var applied atomic.Int64
	agent := &Server{StateDir: t.TempDir()}
	config := release.config("1.2.3", func(_ context.Context, _, _ string) error {
		applied.Add(1)
		return nil
	})
	agent.SelfUpdate = config
	agent.checkSelfUpdateWithVerifier(t.Context(), config, func(string) error { return nil })
	if applied.Load() != 0 {
		t.Fatal("binary with a foreign signature was applied")
	}
	if updates, _ := filepath.Glob(filepath.Join(agent.StateDir, "updates", release.binaryName)); len(updates) != 0 {
		t.Fatalf("unsigned binary was staged: %v", updates)
	}
}

func TestStagedUpdateIsReVerifiedBeforeUse(t *testing.T) {
	sign := useTestReleaseKey(t)
	release := newFakeRelease(t, "1.2.4", []byte("new shell agent"), sign, true)
	agent := &Server{StateDir: t.TempDir()}
	updateDir := filepath.Join(agent.StateDir, "updates")
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(updateDir, release.binaryName)
	if err := os.WriteFile(staged, []byte("tampered while waiting"), 0o700); err != nil {
		t.Fatal(err)
	}
	var appliedPath string
	config := release.config("1.2.3", func(_ context.Context, path, _ string) error {
		appliedPath = path
		return nil
	})
	agent.SelfUpdate = config
	agent.checkSelfUpdateWithVerifier(t.Context(), config, func(string) error { return nil })
	if appliedPath != staged {
		t.Fatalf("applied path = %q, want %q", appliedPath, staged)
	}
	if release.downloads.Load() != 1 {
		t.Fatalf("tampered staged binary was reused instead of re-downloaded (downloads = %d)", release.downloads.Load())
	}
	data, err := os.ReadFile(staged)
	if err != nil || string(data) != "new shell agent" {
		t.Fatalf("staged binary = %q, %v", data, err)
	}
	expected := stagedExpectation{SHA256: hex.EncodeToString(sumOf(release.binary)), Signature: release.signature}
	if err := verifyStagedAgent(staged, expected, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("tampered again"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := verifyStagedAgent(staged, expected, func(string) error { return nil }); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("re-verification accepted a tampered binary: %v", err)
	}
}

func TestEmbeddedReleaseSigningKey(t *testing.T) {
	key, err := parseEd25519PublicKey(releaseSigningPublicKeyPEM)
	if err != nil || len(key) != ed25519.PublicKeySize {
		t.Fatalf("embedded key = %v, %v", key, err)
	}
	if !strings.Contains(releaseSigningPublicKeyPEM, "MCowBQYDK2VwAyEAN7uT22H3riIuApXQfQYREO7jr78DgAdwz6EwgPTc7as=") {
		t.Fatal("embedded key does not match the expected release public key")
	}
}

func TestBeginUpdateBlocksNewBridges(t *testing.T) {
	server := &Server{}
	if !server.beginUpdate() {
		t.Fatal("beginUpdate unexpectedly failed")
	}
	if release, allowed := server.lockBridgeOpen(); allowed || release != nil {
		t.Fatal("bridge open was allowed during update")
	}
	server.cancelUpdate()
	if release, allowed := server.lockBridgeOpen(); !allowed || release == nil {
		t.Fatal("bridge open remained blocked after update cancellation")
	} else {
		release()
	}
}

func TestTryBeginUpdateCanIgnoreActiveBridges(t *testing.T) {
	server := &Server{}
	server.activeBridges.Store(1)
	if server.beginUpdate() {
		t.Fatal("beginUpdate succeeded while a bridge was active")
	}
	if !server.tryBeginUpdate(true) {
		t.Fatal("forced update reservation failed with an active bridge")
	}
	if release, allowed := server.lockBridgeOpen(); allowed || release != nil {
		t.Fatal("bridge open was allowed during a forced update")
	}
}

// An update that killed the agent without installing (a blocked helper) is
// not retried on every hourly check.
func TestUnfinishedUpdateAttemptBacksOff(t *testing.T) {
	sign := useTestReleaseKey(t)
	release := newFakeRelease(t, "1.2.4", []byte("new shell agent"), sign, true)
	var applied atomic.Int64
	agent := &Server{StateDir: t.TempDir()}
	config := release.config("1.2.3", func(_ context.Context, _, _ string) error {
		applied.Add(1)
		return nil
	})
	agent.SelfUpdate = config
	agent.checkSelfUpdateWithVerifier(t.Context(), config, func(string) error { return nil })
	if applied.Load() != 1 {
		t.Fatalf("first attempt count = %d", applied.Load())
	}
	// The process is still 1.2.3 afterwards: the attempt did not complete.
	agent.cancelUpdate()
	agent.checkSelfUpdateWithVerifier(t.Context(), config, func(string) error { return nil })
	if applied.Load() != 1 {
		t.Fatalf("a failed version was retried inside the backoff window (%d attempts)", applied.Load())
	}
	attempt, ok := agent.recentUpdateAttempt("1.2.4")
	if !ok || attempt.Version != "1.2.4" {
		t.Fatalf("attempt record = %#v %v", attempt, ok)
	}
	// After the window the release is tried again.
	attempt.At = time.Now().Add(-updateAttemptBackoff - time.Minute)
	data, _ := json.Marshal(attempt)
	if err := os.WriteFile(agent.updateAttemptPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	agent.checkSelfUpdateWithVerifier(t.Context(), config, func(string) error { return nil })
	if applied.Load() != 2 {
		t.Fatalf("attempts after the backoff = %d, want 2", applied.Load())
	}
}

func TestCompletedUpdateClearsItsAttempt(t *testing.T) {
	agent := &Server{StateDir: t.TempDir()}
	agent.recordUpdateAttempt("1.2.4")
	agent.clearCompletedUpdateAttempt("1.2.3")
	if _, ok := agent.recentUpdateAttempt("1.2.4"); !ok {
		t.Fatal("an older running version cleared the attempt")
	}
	agent.clearCompletedUpdateAttempt("v1.2.4")
	if _, err := os.Stat(agent.updateAttemptPath()); !os.IsNotExist(err) {
		t.Fatalf("the completed attempt was not cleared: %v", err)
	}
}
