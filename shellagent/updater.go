package shellagent

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/imaging"
)

// releaseSigningPublicKeyPEM is the Ed25519 public key that verifies detached
// signatures on release assets (`<asset>.sig` = base64(Ed25519(ASCII sha256-hex))).
const releaseSigningPublicKeyPEM = `-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAN7uT22H3riIuApXQfQYREO7jr78DgAdwz6EwgPTc7as=
-----END PUBLIC KEY-----
`

// releaseSigningPublicKey is a variable so tests can substitute a key pair.
var releaseSigningPublicKey = mustParseEd25519PublicKey(releaseSigningPublicKeyPEM)

func mustParseEd25519PublicKey(pemText string) ed25519.PublicKey {
	key, err := parseEd25519PublicKey(pemText)
	if err != nil {
		panic(err)
	}
	return key
}

func parseEd25519PublicKey(pemText string) (ed25519.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("release signing key is not a PEM public key")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("release signing key is not Ed25519")
	}
	return key, nil
}

// verifyReleaseSignature checks a detached signature over the ASCII sha256
// hex digest of an asset.
func verifyReleaseSignature(sha256Hex, signatureBase64 string) error {
	signature, err := base64.StdEncoding.DecodeString(strings.TrimSpace(signatureBase64))
	if err != nil || len(signature) != ed25519.SignatureSize {
		return errors.New("release signature is malformed")
	}
	if !ed25519.Verify(releaseSigningPublicKey, []byte(strings.ToLower(sha256Hex)), signature) {
		return errors.New("release signature does not match the binary")
	}
	return nil
}

// AgentVersion and AgentRepository are replaced by the release build with
// ldflags. Development builds keep self-update disabled by default.
var AgentVersion = "dev"
var AgentRepository = "amitbet/dynapp-agent"

const (
	DefaultSelfUpdateInterval   = time.Hour
	DefaultMaxBridgeUpdateDelay = 2 * time.Hour
	bridgeUpdatePollInterval    = 50 * time.Millisecond
	maxAgentBinaryBytes         = 256 * 1024 * 1024
	maxCompanionLibraryBytes    = 64 * 1024 * 1024
)

// companionLibraryName is the TurboJPEG library a release ships beside the
// agent (shellagent/imaging loads it only from there), or "" where the
// platform has none. A variable so tests can use one on every platform.
var companionLibraryName = imaging.TurboJPEGLibraryName

// verifyDownloadedLibrary checks the platform signature of a staged
// companion library (codesign on macOS). Replaceable in tests.
var verifyDownloadedLibrary = verifyDownloadedLibrarySignature

// CompanionLibraryName is the file name of the library that ships beside the
// agent executable, or "" when this platform ships none.
func CompanionLibraryName() string { return companionLibraryName() }

// companionLibraryAssetName is the release asset of the library that ships
// with binaryAsset: dynapp-shell-agent-<v>-<os>-<arch>.<library file name>.
func companionLibraryAssetName(binaryAsset string) string {
	name := companionLibraryName()
	if name == "" {
		return ""
	}
	return strings.TrimSuffix(binaryAsset, ".exe") + "." + name
}

// StagedCompanionLibrary is where the updater stages the library released
// with the staged agent binary at stagedBinary, or "" when the platform ships
// none. The file exists only when that release ships one and it verified.
func StagedCompanionLibrary(stagedBinary string) string {
	name := companionLibraryAssetName(filepath.Base(stagedBinary))
	if name == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(stagedBinary), name)
}

// SelfUpdateConfig describes the release poller. OnUpdate runs only after the
// downloaded binary passes its checksum and the agent has reserved the bridge
// set for shutdown. Active bridges may defer that reservation for up to
// MaxBridgeDelay.
type SelfUpdateConfig struct {
	Enabled    bool
	Repository string
	Version    string
	Interval   time.Duration
	APIBaseURL string
	HTTPClient *http.Client
	OnUpdate   func(context.Context, string, string) error
	// OnRestart restarts the agent into the binary a package manager already
	// installed in place (an apt upgrade). The string is the new version.
	OnRestart func(context.Context, string) error
	// MaxBridgeDelay is how long active TCP, UDP, or RDP bridges may defer a
	// staged update. Zero means DefaultMaxBridgeUpdateDelay.
	MaxBridgeDelay time.Duration
}

func DefaultSelfUpdateConfig() SelfUpdateConfig {
	return SelfUpdateConfig{
		Enabled:    isReleaseVersion(AgentVersion),
		Repository: AgentRepository,
		Version:    AgentVersion,
		Interval:   DefaultSelfUpdateInterval,
	}
}

type githubRelease struct {
	TagName    string        `json:"tag_name"`
	Assets     []githubAsset `json:"assets"`
	Draft      bool          `json:"draft"`
	Prerelease bool          `json:"prerelease"`
}

type githubAsset struct {
	Name       string `json:"name"`
	BrowserURL string `json:"browser_download_url"`
	Size       int64  `json:"size"`
}

func (s *Server) startSelfUpdater() {
	s.mu.Lock()
	if s.selfUpdateCancel != nil {
		s.mu.Unlock()
		return
	}
	config := s.SelfUpdate
	if config.Version == "" {
		config.Version = AgentVersion
	}
	if config.Repository == "" {
		config.Repository = AgentRepository
	}
	if config.Interval <= 0 {
		config.Interval = DefaultSelfUpdateInterval
	}
	if config.APIBaseURL == "" {
		config.APIBaseURL = "https://api.github.com"
	}
	if !config.Enabled {
		log.Printf("self-update disabled: configuration")
		s.mu.Unlock()
		return
	}
	if !isReleaseVersion(config.Version) {
		log.Printf("self-update disabled: version %q is not a release version", config.Version)
		s.mu.Unlock()
		return
	}
	if config.OnUpdate == nil {
		log.Printf("self-update disabled: update callback is not configured")
		s.mu.Unlock()
		return
	}
	s.clearCompletedUpdateAttempt(config.Version)
	if install, ok := detectPackagedInstall(); ok {
		if config.OnRestart == nil {
			log.Printf("self-update disabled: %s owns %s and no restart callback is configured", install.Manager, install.Executable)
			s.mu.Unlock()
			return
		}
		log.Printf("self-update: %s owns %s and upgrades it; the agent restarts into each newer version it installs", install.Manager, install.Executable)
		ctx, cancel := context.WithCancel(context.Background())
		s.selfUpdateCancel = cancel
		s.selfUpdateConfig = config
		s.packaged = &install
		s.mu.Unlock()
		go s.runPackagedWatcher(ctx, config, install)
		return
	}
	log.Printf("self-update enabled: current=%s repository=%s interval=%s; checking now", config.Version, config.Repository, config.Interval)
	ctx, cancel := context.WithCancel(context.Background())
	s.selfUpdateCancel = cancel
	s.selfUpdateConfig = config
	s.mu.Unlock()
	go s.runSelfUpdater(ctx, config)
}

func (s *Server) runSelfUpdater(ctx context.Context, config SelfUpdateConfig) {
	s.installMissingCompanionLibrary(ctx, config)
	// Check once at startup so an agent that was offline at release time does
	// not wait another hour. The ticker then keeps the normal one-hour cadence.
	s.checkSelfUpdate(ctx, config)
	ticker := time.NewTicker(config.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkSelfUpdate(ctx, config)
		}
	}
}

func (s *Server) checkSelfUpdate(ctx context.Context, config SelfUpdateConfig) {
	s.checkSelfUpdateWithVerifier(ctx, config, verifyDownloadedAgentSignature)
}

func (s *Server) checkSelfUpdateWithVerifier(ctx context.Context, config SelfUpdateConfig, verifySignature func(string) error) {
	log.Printf("self-update check started: current=%s repository=%s", config.Version, config.Repository)
	release, assets, err := findAgentUpdate(ctx, config)
	if err != nil {
		s.updateFailed("update check failed: %v", err)
		return
	}
	if !newerRelease(release.TagName, config.Version) {
		log.Printf("self-update check complete: current=%s latest=%s; no update needed", config.Version, release.TagName)
		return
	}
	log.Printf("self-update available: current=%s latest=%s", config.Version, release.TagName)
	if attempt, ok := s.recentUpdateAttempt(normalizedReleaseVersion(release.TagName)); ok {
		log.Printf("DynApp Shell agent: skipping %s; the attempt at %s did not complete, retrying after %s",
			release.TagName, attempt.At.Format(time.RFC3339), attempt.At.Add(updateAttemptBackoff).Format(time.RFC3339))
		return
	}
	s.applyAgentUpdate(ctx, config, release.TagName, assets, verifySignature)
}

func (s *Server) applyAgentUpdate(ctx context.Context, config SelfUpdateConfig, tag string, assets agentReleaseAssets, verifySignature func(string) error) {
	path, expected, err := s.stageAgentUpdate(ctx, assets, tag, verifySignature)
	if err != nil {
		s.updateFailed("update download failed: %v", err)
		return
	}
	force, proceed := s.waitForIdleBridges(ctx, config.bridgeUpdateDelay())
	if !proceed {
		return
	}
	if force {
		log.Printf("DynApp Shell agent: applying update %s after waiting %s with %d active bridge(s)", tag, config.bridgeUpdateDelay(), s.ActiveBridges())
	}
	if !s.tryBeginUpdate(force) {
		return
	}
	// The staged files sat on disk while bridges drained; verify them again
	// right before handing them to the update helper.
	if err := verifyStagedUpdate(path, expected, verifySignature); err != nil {
		s.cancelUpdate()
		_ = os.Remove(path)
		if library := StagedCompanionLibrary(path); library != "" {
			_ = os.Remove(library)
		}
		s.updateFailed("staged update %s failed re-verification: %v", tag, err)
		return
	}
	// Recorded first: if the update kills this process without installing
	// (antivirus stopping a helper, for example), the next run backs off.
	s.recordUpdateAttempt(normalizedReleaseVersion(tag))
	if err := config.OnUpdate(ctx, path, normalizedReleaseVersion(tag)); err != nil {
		s.cancelUpdate()
		s.updateFailed("applying update %s failed: %v", tag, err)
	}
}

func (config SelfUpdateConfig) bridgeUpdateDelay() time.Duration {
	if config.MaxBridgeDelay > 0 {
		return config.MaxBridgeDelay
	}
	return DefaultMaxBridgeUpdateDelay
}

func (s *Server) setBridgeWait(deadline time.Time) {
	s.updateMu.Lock()
	s.updateBridgeWait = deadline
	s.updateMu.Unlock()
}

// bridgeWaitDeadline is when a pending update stops waiting for active
// bridges, or zero when no update is waiting for them.
func (s *Server) bridgeWaitDeadline() time.Time {
	s.updateMu.RLock()
	defer s.updateMu.RUnlock()
	return s.updateBridgeWait
}

func (s *Server) waitForIdleBridges(ctx context.Context, limit time.Duration) (force, proceed bool) {
	if s.ActiveBridges() == 0 {
		return false, true
	}
	if ctx.Err() != nil {
		return false, false
	}
	if s.updateForce.Load() {
		return true, true
	}
	deadline := s.bridgeDeferralDeadline(limit)
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return s.ActiveBridges() != 0, true
	}
	log.Printf("DynApp Shell agent: update downloaded; waiting up to %s for %d active bridge(s)", remaining.Round(time.Millisecond), s.ActiveBridges())
	s.setBridgeWait(deadline)
	defer s.setBridgeWait(time.Time{})
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	ticker := time.NewTicker(bridgeUpdatePollInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return false, false
		}
		if s.ActiveBridges() == 0 {
			return false, true
		}
		if s.updateForce.Load() {
			log.Printf("DynApp Shell agent: update forced; closing %d active bridge(s)", s.ActiveBridges())
			return true, true
		}
		select {
		case <-ctx.Done():
			return false, false
		case <-timer.C:
			if ctx.Err() != nil {
				return false, false
			}
			return s.ActiveBridges() != 0, true
		case <-ticker.C:
		}
	}
}

func fetchLatestRelease(ctx context.Context, config SelfUpdateConfig) (githubRelease, error) {
	return fetchRelease(ctx, config, "latest")
}

// findAgentUpdate checks recent stable releases when the latest is missing
// assets for this platform. The selected version must advance the install.
func findAgentUpdate(ctx context.Context, config SelfUpdateConfig) (githubRelease, agentReleaseAssets, error) {
	latest, err := fetchLatestRelease(ctx, config)
	if err != nil || !newerRelease(latest.TagName, config.Version) {
		return latest, agentReleaseAssets{}, err
	}
	assets, err := selectAgentAssets(latest, latest.TagName)
	if err == nil {
		return latest, assets, nil
	}
	latestErr := fmt.Errorf("release %s has no usable %s asset: %w", latest.TagName, runtime.GOOS, err)
	if !errors.Is(err, errMissingAgentAsset) {
		return latest, agentReleaseAssets{}, latestErr
	}

	var releases []githubRelease
	if err := fetchReleaseJSON(ctx, config, "?per_page=20", &releases); err != nil {
		return latest, agentReleaseAssets{}, fmt.Errorf("%w; check previous releases: %w", latestErr, err)
	}
	best := githubRelease{TagName: config.Version}
	for _, release := range releases {
		if release.Draft || release.Prerelease || !newerRelease(latest.TagName, release.TagName) || !newerRelease(release.TagName, best.TagName) {
			continue
		}
		if candidate, err := selectAgentAssets(release, release.TagName); err == nil {
			best, assets = release, candidate
		}
	}
	if assets.Binary.Name == "" {
		return latest, agentReleaseAssets{}, latestErr
	}
	return best, assets, nil
}

// fetchRelease reads releases/latest or releases/tags/<tag>.
func fetchRelease(ctx context.Context, config SelfUpdateConfig, which string) (githubRelease, error) {
	var release githubRelease
	err := fetchReleaseJSON(ctx, config, "/"+which, &release)
	return release, err
}

func fetchReleaseJSON(ctx context.Context, config SelfUpdateConfig, suffix string, dest any) error {
	if !validRepository(config.Repository) {
		return errors.New("invalid GitHub repository")
	}
	base := strings.TrimRight(config.APIBaseURL, "/")
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/repos/"+config.Repository+"/releases"+suffix, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "dynapp-shell-agent/"+config.Version)
	client := config.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("GitHub returned HTTP %d", response.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(response.Body, 4*1024*1024)).Decode(dest)
}

var errMissingAgentAsset = errors.New("required release asset is missing")

type agentReleaseAssets struct {
	Binary, Checksum, Signature githubAsset
	// Library, LibraryChecksum and LibrarySignature are the companion
	// TurboJPEG library; empty when the release ships none for this platform.
	Library, LibraryChecksum, LibrarySignature githubAsset
}

// stagedExpectation is what a staged binary must still satisfy when reused.
type stagedExpectation struct {
	SHA256    string
	Signature string
	// Library is set when the release ships a companion library, staged at
	// StagedCompanionLibrary(binary).
	Library *stagedExpectation
}

func selectAgentAssets(release githubRelease, tag string) (agentReleaseAssets, error) {
	version := normalizedReleaseVersion(tag)
	base := fmt.Sprintf("dynapp-shell-agent-%s-%s-%s", version, runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		base += ".exe"
	}
	library := companionLibraryAssetName(base)
	var assets agentReleaseAssets
	for _, asset := range release.Assets {
		switch asset.Name {
		case base:
			assets.Binary = asset
		case base + ".sha256":
			assets.Checksum = asset
		case base + ".sig":
			assets.Signature = asset
		}
		if library == "" {
			continue
		}
		switch asset.Name {
		case library:
			assets.Library = asset
		case library + ".sha256":
			assets.LibraryChecksum = asset
		case library + ".sig":
			assets.LibrarySignature = asset
		}
	}
	if assets.Binary.Name == "" || assets.Checksum.Name == "" || assets.Binary.BrowserURL == "" || assets.Checksum.BrowserURL == "" {
		return agentReleaseAssets{}, fmt.Errorf("%w: binary or checksum sidecar", errMissingAgentAsset)
	}
	if assets.Signature.Name == "" || assets.Signature.BrowserURL == "" {
		return agentReleaseAssets{}, fmt.Errorf("%w: detached .sig signature", errMissingAgentAsset)
	}
	if assets.Binary.Size <= 0 || assets.Binary.Size > maxAgentBinaryBytes {
		return agentReleaseAssets{}, errors.New("binary size is invalid")
	}
	// Releases made before the library shipped have none; the agent then
	// keeps the Go decoder. One that ships it must ship it whole.
	if assets.Library.Name != "" {
		if assets.Library.BrowserURL == "" || assets.LibraryChecksum.BrowserURL == "" || assets.LibrarySignature.BrowserURL == "" {
			return agentReleaseAssets{}, fmt.Errorf("%w: companion library, checksum or signature", errMissingAgentAsset)
		}
		if assets.Library.Size <= 0 || assets.Library.Size > maxCompanionLibraryBytes {
			return agentReleaseAssets{}, errors.New("companion library size is invalid")
		}
	}
	return assets, nil
}

// verifyStagedUpdate re-checks the staged binary and, when the release ships
// one, its companion library.
func verifyStagedUpdate(path string, expected stagedExpectation, verifySignature func(string) error) error {
	if err := verifyStagedAgent(path, expected, verifySignature); err != nil {
		return err
	}
	if expected.Library == nil {
		return nil
	}
	library := StagedCompanionLibrary(path)
	if library == "" {
		return errors.New("this platform ships no companion library")
	}
	if err := verifyStagedLibrary(library, *expected.Library); err != nil {
		return fmt.Errorf("companion library: %w", err)
	}
	return nil
}

// verifyStagedLibrary checks a staged companion library like a binary:
// sha256, detached Ed25519 signature, and codesign on macOS.
func verifyStagedLibrary(path string, expected stagedExpectation) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxCompanionLibraryBytes {
		return errors.New("staged library is not a regular file")
	}
	actual, err := fileSHA256(path)
	if err != nil {
		return err
	}
	if !strings.EqualFold(actual, expected.SHA256) {
		return errors.New("staged library checksum mismatch")
	}
	if err := verifyReleaseSignature(actual, expected.Signature); err != nil {
		return err
	}
	return verifyDownloadedLibrary(path)
}

// verifyStagedAgent re-checks a binary on disk: sha256, detached Ed25519
// signature, and the platform signature (codesign on macOS).
func verifyStagedAgent(path string, expected stagedExpectation, verifySignature func(string) error) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxAgentBinaryBytes {
		return errors.New("staged update is not a regular file")
	}
	actual, err := fileSHA256(path)
	if err != nil {
		return err
	}
	if !strings.EqualFold(actual, expected.SHA256) {
		return errors.New("staged update checksum mismatch")
	}
	if err := verifyReleaseSignature(actual, expected.Signature); err != nil {
		return err
	}
	if verifySignature == nil {
		verifySignature = verifyDownloadedAgentSignature
	}
	return verifySignature(path)
}

func (s *Server) stageAgentUpdate(ctx context.Context, assets agentReleaseAssets, version string, verifySignature func(string) error) (string, stagedExpectation, error) {
	stateDir := s.StateDir
	if stateDir == "" {
		var err error
		stateDir, err = DefaultStateDir()
		if err != nil {
			return "", stagedExpectation{}, err
		}
	}
	updateDir := filepath.Join(stateDir, "updates")
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		return "", stagedExpectation{}, err
	}
	client := s.SelfUpdate.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	path := filepath.Join(updateDir, assets.Binary.Name)
	expected, err := stageVerifiedAsset(ctx, client, path, assets.Binary, assets.Checksum, assets.Signature, func(file string, expected stagedExpectation) error {
		return verifyStagedAgent(file, expected, verifySignature)
	})
	if err != nil {
		return "", stagedExpectation{}, fmt.Errorf("release %s: %w", version, err)
	}
	library := StagedCompanionLibrary(path)
	if assets.Library.Name == "" {
		// Never install a library left from another download of this name.
		if library != "" {
			_ = os.Remove(library)
		}
		return path, expected, nil
	}
	if library == "" || filepath.Base(library) != assets.Library.Name {
		return "", stagedExpectation{}, fmt.Errorf("release %s: unexpected companion library %s", version, assets.Library.Name)
	}
	libraryExpected, err := stageVerifiedAsset(ctx, client, library, assets.Library, assets.LibraryChecksum, assets.LibrarySignature, verifyStagedLibrary)
	if err != nil {
		return "", stagedExpectation{}, fmt.Errorf("release %s companion library: %w", version, err)
	}
	expected.Library = &libraryExpected
	return path, expected, nil
}

// stageVerifiedAsset downloads asset to path after its checksum and detached
// signature, unless a copy already there passes the same checks.
func stageVerifiedAsset(ctx context.Context, client *http.Client, path string, asset, checksum, signatureAsset githubAsset, verify func(string, stagedExpectation) error) (stagedExpectation, error) {
	expectedSHA, err := downloadChecksum(ctx, client, checksum.BrowserURL)
	if err != nil {
		return stagedExpectation{}, err
	}
	signature, err := downloadSignature(ctx, client, signatureAsset.BrowserURL)
	if err != nil {
		return stagedExpectation{}, err
	}
	expected := stagedExpectation{SHA256: expectedSHA, Signature: signature}
	if info, statErr := os.Stat(path); statErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
		// A previously staged file is only reused after it passes the same
		// checks a fresh download would.
		if err := verify(path, expected); err == nil {
			return expected, nil
		}
		_ = os.Remove(path)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".agent-*.download")
	if err != nil {
		return stagedExpectation{}, err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := downloadAsset(ctx, client, asset.BrowserURL, temporary); err != nil {
		_ = temporary.Close()
		return stagedExpectation{}, err
	}
	if err := temporary.Chmod(0o700); err != nil {
		_ = temporary.Close()
		return stagedExpectation{}, err
	}
	if err := temporary.Close(); err != nil {
		return stagedExpectation{}, err
	}
	if err := verify(temporaryPath, expected); err != nil {
		return stagedExpectation{}, err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return stagedExpectation{}, err
	}
	return expected, nil
}

func downloadSignature(ctx context.Context, client *http.Client, assetURL string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("signature asset returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return "", err
	}
	signature := strings.TrimSpace(string(data))
	if decoded, err := base64.StdEncoding.DecodeString(signature); err != nil || len(decoded) != ed25519.SignatureSize {
		return "", errors.New("signature asset is invalid")
	}
	return signature, nil
}

func downloadAsset(ctx context.Context, client *http.Client, assetURL string, destination *os.File) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("asset returned HTTP %d", response.StatusCode)
	}
	if response.ContentLength > maxAgentBinaryBytes {
		return errors.New("asset is too large")
	}
	count, err := io.Copy(destination, io.LimitReader(response.Body, maxAgentBinaryBytes+1))
	if err != nil {
		return err
	}
	if count <= 0 || count > maxAgentBinaryBytes {
		return errors.New("asset size is invalid")
	}
	return nil
}

func downloadChecksum(ctx context.Context, client *http.Client, assetURL string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("checksum asset returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 || len(fields[0]) != sha256.Size*2 {
		return "", errors.New("checksum asset is invalid")
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return "", errors.New("checksum asset is not hexadecimal")
	}
	return fields[0], nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func validRepository(repository string) bool {
	parts := strings.Split(repository, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	for _, part := range parts {
		for _, char := range part {
			if !(char == '-' || char == '_' || char == '.' || char >= '0' && char <= '9' || char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z') {
				return false
			}
		}
	}
	return true
}

func normalizedReleaseVersion(value string) string {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "v")
	if index := strings.IndexAny(value, "-+"); index >= 0 {
		value = value[:index]
	}
	return value
}

// IsReleaseBuild reports a signed release build, as opposed to `go run` or a
// local build whose path should not be registered with the OS.
func IsReleaseBuild() bool { return isReleaseVersion(AgentVersion) }

func isReleaseVersion(value string) bool {
	parts := strings.Split(normalizedReleaseVersion(value), ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, char := range part {
			if char < '0' || char > '9' {
				return false
			}
		}
	}
	return true
}

func newerRelease(latest, current string) bool {
	if !isReleaseVersion(latest) || !isReleaseVersion(current) {
		return false
	}
	parse := func(value string) [3]int64 {
		parts := strings.Split(normalizedReleaseVersion(value), ".")
		var result [3]int64
		for index, part := range parts {
			result[index], _ = strconv.ParseInt(part, 10, 64)
		}
		return result
	}
	left, right := parse(latest), parse(current)
	for index := range left {
		if left[index] != right[index] {
			return left[index] > right[index]
		}
	}
	return false
}

// updateAttemptBackoff keeps a release that failed to install from being
// retried, and failing again, on every hourly check.
const updateAttemptBackoff = 12 * time.Hour

type updateAttempt struct {
	Version string    `json:"version"`
	At      time.Time `json:"at"`
}

func (s *Server) updateAttemptPath() string {
	if s.StateDir == "" {
		return ""
	}
	return filepath.Join(s.StateDir, "update-attempt.json")
}

func (s *Server) recordUpdateAttempt(version string) {
	path := s.updateAttemptPath()
	if path == "" {
		return
	}
	data, _ := json.Marshal(updateAttempt{Version: version, At: time.Now().UTC()})
	_ = os.WriteFile(path, data, 0o600)
}

// RecordUpdateAttempt marks version as attempted, so the updater backs off
// from it. The command package calls it after rolling back a failed update.
func (s *Server) RecordUpdateAttempt(version string) {
	s.recordUpdateAttempt(version)
}

// recentUpdateAttempt reports an unfinished attempt at this version inside
// the backoff window. A running agent of that version clears it at startup.
func (s *Server) recentUpdateAttempt(version string) (updateAttempt, bool) {
	path := s.updateAttemptPath()
	if path == "" {
		return updateAttempt{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return updateAttempt{}, false
	}
	var attempt updateAttempt
	if json.Unmarshal(data, &attempt) != nil || attempt.Version != version {
		return updateAttempt{}, false
	}
	return attempt, time.Since(attempt.At) < updateAttemptBackoff
}

func (s *Server) clearCompletedUpdateAttempt(current string) {
	path := s.updateAttemptPath()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var attempt updateAttempt
	if json.Unmarshal(data, &attempt) == nil && normalizedReleaseVersion(attempt.Version) == normalizedReleaseVersion(current) {
		_ = os.Remove(path)
	}
}
