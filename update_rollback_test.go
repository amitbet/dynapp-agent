package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent"
)

func TestWaitForUpdatedAgentSucceedsWhenHealthy(t *testing.T) {
	var calls atomic.Int32
	healthy := func(string) bool { return calls.Add(1) >= 3 }
	if err := waitForUpdatedAgent(make(chan error), "addr", 5*time.Second, healthy); err != nil {
		t.Fatal(err)
	}
}

func TestWaitForUpdatedAgentFailsWhenProcessExits(t *testing.T) {
	exited := make(chan error, 1)
	exited <- errors.New("exit status 1")
	if err := waitForUpdatedAgent(exited, "addr", 5*time.Second, func(string) bool { return false }); err == nil {
		t.Fatal("expected failure after the new agent exited")
	}
}

func TestWaitForUpdatedAgentTimesOut(t *testing.T) {
	if err := waitForUpdatedAgent(make(chan error), "addr", 50*time.Millisecond, func(string) bool { return false }); err == nil {
		t.Fatal("expected a timeout")
	}
}

func TestRestorePreviousExecutable(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "agent.exe")
	backup := executable + ".old-1"
	if err := os.WriteFile(executable, []byte("new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := restorePreviousExecutable(backup, executable); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil || string(data) != "old" {
		t.Fatalf("executable = %q, %v; want the previous agent", data, err)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("backup should be gone: %v", err)
	}
}

func TestRestorePreviousExecutableWhenNewOneIsMissing(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "agent.exe")
	backup := executable + ".old-1"
	if err := os.WriteFile(backup, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := restorePreviousExecutable(backup, executable); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(executable); string(data) != "old" {
		t.Fatalf("executable = %q, want the previous agent", data)
	}
}

// companionFixture lays out an installed agent and a downloaded update in
// the updates folder, each with a companion library when the platform ships
// one. It returns the install target and the staged update binary.
func companionFixture(t *testing.T, installedLibrary bool) (executable, staged string) {
	t.Helper()
	if shellagent.CompanionLibraryName() == "" {
		t.Skip("this platform ships no companion library")
	}
	dir := t.TempDir()
	executable = filepath.Join(dir, "bin", "dynapp-shell-agent")
	staged = filepath.Join(dir, "updates", "dynapp-shell-agent-0.1.5-"+runtime.GOOS+"-"+runtime.GOARCH)
	for _, file := range []struct {
		path, data string
	}{
		{executable, "old agent"},
		{staged, "new agent"},
		{shellagent.StagedCompanionLibrary(staged), "new library"},
	} {
		if err := os.MkdirAll(filepath.Dir(file.path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file.path, []byte(file.data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if installedLibrary {
		if err := os.WriteFile(companionLibraryTarget(executable), []byte("old library"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return executable, staged
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if want == "" {
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s = %q, %v; want no file", path, data, err)
		}
		return
	}
	if err != nil || string(data) != want {
		t.Fatalf("%s = %q, %v; want %q", path, data, err, want)
	}
}

func prepareCompanionUpdate(t *testing.T, staged, executable string) (string, string) {
	t.Helper()
	binary, err := prepareReplacement(staged, executable)
	if err != nil {
		t.Fatal(err)
	}
	library, err := prepareLibraryReplacement(staged, executable)
	if err != nil || library == "" {
		t.Fatalf("prepared library = %q, %v", library, err)
	}
	return binary, library
}

func TestReplaceInstallationInstallsAndRestoresLibraryWithBinary(t *testing.T) {
	executable, staged := companionFixture(t, true)
	library := companionLibraryTarget(executable)
	binarySource, librarySource := prepareCompanionUpdate(t, staged, executable)
	backup, err := replaceInstallation(binarySource, librarySource, executable)
	if err != nil {
		t.Fatal(err)
	}
	assertFile(t, executable, "new agent")
	assertFile(t, library, "new library")
	assertFile(t, backup.Library, "old library")
	if err := restorePreviousInstallation(backup, executable); err != nil {
		t.Fatal(err)
	}
	assertFile(t, executable, "old agent")
	assertFile(t, library, "old library")
	assertFile(t, backup.Binary, "")
	assertFile(t, backup.Library, "")
}

func TestReplaceInstallationRollbackRemovesLibraryThatWasNotThere(t *testing.T) {
	executable, staged := companionFixture(t, false)
	library := companionLibraryTarget(executable)
	binarySource, librarySource := prepareCompanionUpdate(t, staged, executable)
	backup, err := replaceInstallation(binarySource, librarySource, executable)
	if err != nil {
		t.Fatal(err)
	}
	assertFile(t, library, "new library")
	if err := restorePreviousInstallation(backup, executable); err != nil {
		t.Fatal(err)
	}
	assertFile(t, executable, "old agent")
	assertFile(t, library, "")
}

func TestReplaceInstallationKeepsOldLibraryWhenBinaryFails(t *testing.T) {
	executable, staged := companionFixture(t, true)
	library := companionLibraryTarget(executable)
	binarySource, librarySource := prepareCompanionUpdate(t, staged, executable)
	if err := os.Remove(binarySource); err != nil {
		t.Fatal(err)
	}
	if _, err := replaceInstallation(binarySource, librarySource, executable); err == nil {
		t.Fatal("expected the binary replacement to fail")
	}
	assertFile(t, executable, "old agent")
	assertFile(t, library, "old library")
	if matches, _ := filepath.Glob(library + ".old-*"); len(matches) != 0 {
		t.Fatalf("library backup left behind: %v", matches)
	}
}

func TestReplaceInstallationWithoutReleasedLibraryKeepsInstalledOne(t *testing.T) {
	executable, staged := companionFixture(t, true)
	if err := os.Remove(shellagent.StagedCompanionLibrary(staged)); err != nil {
		t.Fatal(err)
	}
	binarySource, err := prepareReplacement(staged, executable)
	if err != nil {
		t.Fatal(err)
	}
	librarySource, err := prepareLibraryReplacement(staged, executable)
	if err != nil || librarySource != "" {
		t.Fatalf("prepared library = %q, %v; want none", librarySource, err)
	}
	backup, err := replaceInstallation(binarySource, librarySource, executable)
	if err != nil {
		t.Fatal(err)
	}
	backup.discard()
	assertFile(t, executable, "new agent")
	assertFile(t, companionLibraryTarget(executable), "old library")
}

func TestRunUpdateHelperInstallsLibraryWithBinary(t *testing.T) {
	executable, staged := companionFixture(t, true)
	library := companionLibraryTarget(executable)
	binarySource, librarySource := prepareCompanionUpdate(t, staged, executable)
	previousStart := startUpdated
	startUpdated = func(string) error { return nil }
	t.Cleanup(func() { startUpdated = previousStart })
	t.Setenv("DYNAPP_UPDATE_SERVICE", "")
	if err := runUpdateHelper(binarySource, librarySource, executable, deadPID(t)); err != nil {
		t.Fatal(err)
	}
	assertFile(t, executable, "new agent")
	assertFile(t, library, "new library")
	if matches, _ := filepath.Glob(library + ".old-*"); len(matches) != 0 {
		t.Fatalf("library backup left behind: %v", matches)
	}
}

func TestCleanupStaleUpdateArtifactsRemovesLibraryLeftovers(t *testing.T) {
	executable, _ := companionFixture(t, true)
	library := companionLibraryTarget(executable)
	stale := []string{library + ".prepared-1", library + ".old-1", library + ".failed-1"}
	for _, path := range stale {
		if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cleanupStaleUpdateArtifacts(t.TempDir(), executable)
	for _, path := range stale {
		assertFile(t, path, "")
	}
	assertFile(t, library, "old library")
}
