package shellagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// agentExecutable is the resolved path of the running agent. Replaceable in
// tests.
var agentExecutable = func() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	return executable, nil
}

// installMissingCompanionLibrary puts the TurboJPEG library the running
// release ships beside the executable when none is there. Agents updated by
// an updater that predates the library replaced only their binary; without
// this they would keep the Go decoder until the next release. The library is
// verified like an update (sha256, Ed25519 signature, codesign on macOS) and
// takes effect when the agent next starts.
func (s *Server) installMissingCompanionLibrary(ctx context.Context, config SelfUpdateConfig) {
	name := companionLibraryName()
	if name == "" {
		return
	}
	executable, err := agentExecutable()
	if err != nil {
		return
	}
	target := filepath.Join(filepath.Dir(executable), name)
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return
	}
	release, err := fetchRelease(ctx, config, "tags/v"+normalizedReleaseVersion(config.Version))
	if err != nil {
		log.Printf("DynApp Shell agent: %s is missing; reading release %s failed: %v", name, config.Version, err)
		return
	}
	assets, err := selectAgentAssets(release, release.TagName)
	if err != nil || assets.Library.Name == "" {
		log.Printf("DynApp Shell agent: %s is missing and release %s does not ship it; JPEG resizing uses Go", name, config.Version)
		return
	}
	stateDir := s.StateDir
	if stateDir == "" {
		if stateDir, err = DefaultStateDir(); err != nil {
			return
		}
	}
	updateDir := filepath.Join(stateDir, "updates")
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		return
	}
	client := config.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	staged := filepath.Join(updateDir, assets.Library.Name)
	if _, err := stageVerifiedAsset(ctx, client, staged, assets.Library, assets.LibraryChecksum, assets.LibrarySignature, verifyStagedLibrary); err != nil {
		log.Printf("DynApp Shell agent: downloading %s for %s failed: %v", name, config.Version, err)
		return
	}
	defer os.Remove(staged)
	if err := installFileAtomically(staged, target); err != nil {
		log.Printf("DynApp Shell agent: installing %s beside the agent failed: %v", name, err)
		return
	}
	log.Printf("DynApp Shell agent: installed %s from release %s; it is used from the next start", target, config.Version)
}

// installFileAtomically copies source into target's directory and renames
// it into place, so target never holds a partial file.
func installFileAtomically(source, target string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	temporary, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".prepared-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := io.Copy(temporary, input); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Chmod(0o755); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, target); err != nil {
		return fmt.Errorf("rename into place: %w", err)
	}
	return nil
}
