package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent"
)

const updateHelperWait = time.Minute

// helperTakeoverGrace is how long a started helper must stay alive before the
// agent hands over to it. A working helper waits for the agent to exit.
var helperTakeoverGrace = 5 * time.Second

// helperCommand is replaceable so tests can simulate a blocked helper.
var helperCommand = wrapHelperCommand

var startUpdated = startUpdatedAgent
var stopUpdated = stopUpdatedService
var osExit = os.Exit
var waitAfterHelperStart = waitForHelperToTakeOver

func (p *program) scheduleSelfUpdate(ctx context.Context, downloadedPath, version string) error {
	// Publish the handoff before Shutdown can wake the main routine. Both
	// Windows replacement and Unix exec need the current process to stay alive.
	done := make(chan struct{})
	p.updateMu.Lock()
	p.updateDone = done
	p.updateMu.Unlock()
	defer close(done)
	return p.applySelfUpdate(ctx, downloadedPath, version)
}

// scheduleRestart restarts into the binary a package manager installed in
// place, with the same handoff as scheduleSelfUpdate.
func (p *program) scheduleRestart(ctx context.Context, version string) error {
	done := make(chan struct{})
	p.updateMu.Lock()
	p.updateDone = done
	p.updateMu.Unlock()
	defer close(done)
	return p.restartIntoInstalled(ctx, version)
}

func installedExecutable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return resolveInstallPath(path)
}

func resolveInstallPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs, nil
	}
	return resolved, nil
}

func cleanupStaleUpdateArtifacts(updateDir, executable string) {
	patterns := []string{
		filepath.Join(updateDir, ".dynapp-update-helper-*"),
		executable + ".prepared-*",
		executable + ".new-*",
		executable + ".old-*",
		executable + ".failed-*",
	}
	if library := companionLibraryTarget(executable); library != "" {
		patterns = append(patterns, library+".prepared-*", library+".old-*", library+".failed-*")
	}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, match := range matches {
			_ = os.Remove(match)
		}
	}
}

// updatedAgentStartTimeout bounds how long a per-user agent that replaced
// itself waits for the new binary to answer before restoring itself. Startup
// includes a Dyner registration call, so it is generous.
var updatedAgentStartTimeout = 90 * time.Second

// waitForUpdatedAgent waits until an agent answers at address. It fails when
// the new process exits first or the timeout passes.
func waitForUpdatedAgent(exited <-chan error, address string, timeout time.Duration, healthy func(string) bool) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		if healthy(address) {
			return nil
		}
		select {
		case err := <-exited:
			// An agent that exits because another one already serves the
			// address still leaves a working agent behind.
			if healthy(address) {
				return nil
			}
			return fmt.Errorf("the updated agent exited: %v", err)
		case <-deadline.C:
			return fmt.Errorf("the updated agent did not answer on %s within %s", address, timeout)
		case <-tick.C:
		}
	}
}

// restorePreviousExecutable puts the backup made by replaceExecutable back in
// place, keeping the failed binary aside until the next cleanup.
func restorePreviousExecutable(backup, executable string) error {
	failed := executable + fmt.Sprintf(".failed-%d", os.Getpid())
	if err := os.Rename(executable, failed); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("move failed agent aside: %w", err)
	}
	if err := os.Rename(backup, executable); err != nil {
		_ = os.Rename(failed, executable)
		return fmt.Errorf("restore previous agent: %w", err)
	}
	_ = os.Remove(failed)
	return nil
}

// companionLibraryTarget is where the TurboJPEG library that ships with the
// agent lives: beside the executable, the only place shellagent/imaging loads
// it from. Empty where the platform ships none.
func companionLibraryTarget(executable string) string {
	name := shellagent.CompanionLibraryName()
	if name == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(executable), name)
}

// prepareLibraryReplacement copies the library staged with the downloaded
// binary next to its install target. It returns "" when the release ships
// none; the installed library, if any, then stays.
func prepareLibraryReplacement(downloadedPath, executable string) (string, error) {
	staged := shellagent.StagedCompanionLibrary(downloadedPath)
	target := companionLibraryTarget(executable)
	if staged == "" || target == "" {
		return "", nil
	}
	if info, err := os.Stat(staged); err != nil || !info.Mode().IsRegular() {
		return "", nil
	}
	prepared := target + fmt.Sprintf(".prepared-%d", os.Getpid())
	if err := copyFile(staged, prepared, 0o755); err != nil {
		_ = os.Remove(prepared)
		return "", fmt.Errorf("prepare companion library: %w", err)
	}
	return prepared, nil
}

// installBackup is what replaceInstallation moved aside, so a failed update
// puts the binary and its companion library back together.
type installBackup struct {
	Binary        string
	Library       string // previous library, "" when there was none
	LibraryTarget string // "" when the update did not touch the library
}

// replaceInstallation installs the prepared library, then the binary. If the
// binary cannot be installed the library is rolled back, so the two only
// change together.
func replaceInstallation(binarySource, librarySource, executable string) (installBackup, error) {
	var backup installBackup
	if librarySource != "" {
		target := companionLibraryTarget(executable)
		if target == "" || filepath.Dir(librarySource) != filepath.Dir(target) {
			return installBackup{}, errors.New("companion library is not prepared beside the agent")
		}
		previous, err := replaceCompanionFile(librarySource, target)
		if err != nil {
			return installBackup{}, fmt.Errorf("install companion library: %w", err)
		}
		backup.Library, backup.LibraryTarget = previous, target
	}
	binaryBackup, err := replaceExecutable(binarySource, executable)
	if err != nil {
		if restoreErr := backup.restoreLibrary(); restoreErr != nil {
			log.Printf("DynApp Shell agent: %v", restoreErr)
		}
		return installBackup{}, err
	}
	backup.Binary = binaryBackup
	return backup, nil
}

// replaceCompanionFile renames source over target, keeping the previous
// target (if any) as a backup it returns.
func replaceCompanionFile(source, target string) (string, error) {
	backup := target + fmt.Sprintf(".old-%d", os.Getpid())
	if err := os.Rename(target, backup); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("move old library aside: %w", err)
		}
		backup = ""
	}
	if err := os.Rename(source, target); err != nil {
		if backup != "" {
			_ = os.Rename(backup, target)
		}
		return "", err
	}
	return backup, nil
}

// restoreLibrary undoes the library half of replaceInstallation.
func (b installBackup) restoreLibrary() error {
	if b.LibraryTarget == "" {
		return nil
	}
	if b.Library == "" {
		if err := os.Remove(b.LibraryTarget); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove new companion library: %w", err)
		}
		return nil
	}
	if err := restorePreviousExecutable(b.Library, b.LibraryTarget); err != nil {
		return fmt.Errorf("companion library: %w", err)
	}
	return nil
}

// restorePreviousInstallation puts back the binary and library a failed
// update replaced.
func restorePreviousInstallation(backup installBackup, executable string) error {
	return errors.Join(restorePreviousExecutable(backup.Binary, executable), backup.restoreLibrary())
}

// discard removes the backups once the update is in place. A Windows
// library still mapped by the old process stays until the next cleanup.
func (b installBackup) discard() {
	if b.Binary != "" {
		_ = os.Remove(b.Binary)
	}
	if b.Library != "" {
		_ = os.Remove(b.Library)
	}
}

func prepareReplacement(downloadedPath, executable string) (string, error) {
	preparedPath := executable + fmt.Sprintf(".prepared-%d", os.Getpid())
	if err := copyFile(downloadedPath, preparedPath, 0o700); err != nil {
		return "", fmt.Errorf("prepare replacement binary: %w", err)
	}
	return preparedPath, nil
}

func replaceExecutable(source, target string) (string, error) {
	if source == "" || target == "" {
		return "", errors.New("update source or target is missing")
	}
	if source == target {
		return "", errors.New("downloaded update has the same path as the running executable")
	}
	staged := source
	removeStaged := false
	if filepath.Dir(source) != filepath.Dir(target) {
		staged = target + fmt.Sprintf(".new-%d", os.Getpid())
		if err := copyFile(source, staged, 0o700); err != nil {
			return "", fmt.Errorf("copy downloaded agent: %w", err)
		}
		removeStaged = true
		defer func() {
			if removeStaged {
				_ = os.Remove(staged)
			}
		}()
	}
	backup := target + fmt.Sprintf(".old-%d", os.Getpid())
	if err := os.Rename(target, backup); err != nil {
		return "", fmt.Errorf("move old agent aside: %w", err)
	}
	if err := os.Rename(staged, target); err != nil {
		_ = os.Rename(backup, target)
		return "", fmt.Errorf("install new agent: %w", err)
	}
	removeStaged = false
	if staged != source {
		_ = os.Remove(source)
	}
	return backup, nil
}

func (p *program) scheduleHelperUpdate(downloadedPath, executable, version string) error {
	updateDir := filepath.Dir(downloadedPath)
	cleanupStaleUpdateArtifacts(updateDir, executable)
	preparedPath, err := prepareReplacement(downloadedPath, executable)
	if err != nil {
		return err
	}
	preparedLibrary, err := prepareLibraryReplacement(downloadedPath, executable)
	if err != nil {
		_ = os.Remove(preparedPath)
		return err
	}
	removePrepared := func() {
		_ = os.Remove(preparedPath)
		if preparedLibrary != "" {
			_ = os.Remove(preparedLibrary)
		}
	}
	helperPath := filepath.Join(updateDir, fmt.Sprintf(".dynapp-update-helper-%d", os.Getpid()))
	if err := copyFile(executable, helperPath, 0o700); err != nil {
		removePrepared()
		return fmt.Errorf("prepare update helper: %w", err)
	}
	restartArgs, err := json.Marshal(os.Args[1:])
	if err != nil {
		removePrepared()
		_ = os.Remove(helperPath)
		return err
	}
	helperArgs := []string{
		"--update-helper",
		"--update-source", preparedPath,
		"--update-target", executable,
		"--update-parent", strconv.Itoa(os.Getpid()),
	}
	if preparedLibrary != "" {
		helperArgs = append(helperArgs, "--update-library-source", preparedLibrary)
	}
	command := helperCommand(helperPath, helperArgs)
	command.Env = append(os.Environ(), "DYNAPP_UPDATE_RESTART_ARGS="+base64.RawStdEncoding.EncodeToString(restartArgs))
	command.Env = append(command.Env, "DYNAPP_UPDATE_LOG="+filepath.Join(p.server.StateDir, "logs", "update.log"))
	if p.serviceMode {
		command.Env = append(command.Env, "DYNAPP_UPDATE_SERVICE=1")
	}
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	detachUpdateHelper(command)
	if err := command.Start(); err != nil {
		_ = os.Remove(helperPath)
		removePrepared()
		return fmt.Errorf("start update helper: %w", err)
	}
	// A helper killed right after it starts (antivirus blocks an unsigned
	// copy of the agent) must not take the agent down with it: keep serving
	// and report the failure so the updater backs off.
	exited := make(chan error, 1)
	go func() { exited <- command.Wait() }()
	select {
	case waitErr := <-exited:
		_ = os.Remove(helperPath)
		removePrepared()
		return fmt.Errorf("update helper exited before taking over: %v", waitErr)
	case <-time.After(helperTakeoverGrace):
	}
	log.Printf("DynApp Shell agent: applying release %s", version)
	shutdownContext, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := p.server.Shutdown(shutdownContext); err != nil {
		removePrepared()
		return fmt.Errorf("stop agent for update: %w", err)
	}
	waitAfterHelperStart(p.serviceMode)
	return nil
}

func waitForHelperToTakeOver(serviceMode bool) {
	if !serviceMode {
		osExit(0)
		return
	}
	// Stay loaded so KeepAlive does not respawn the old binary. The helper
	// unloads/stops this job, replaces the file, then starts the new service.
	timer := time.NewTimer(2 * updateHelperWait)
	defer timer.Stop()
	<-timer.C
	log.Printf("DynApp Shell agent: update helper did not stop the service")
	osExit(1)
}

// runUpdateHelper replaces target with source and, when librarySource is
// set (prepared beside target), the companion library with it.
func runUpdateHelper(source, librarySource, target string, parentPID int) error {
	closeLog := configureUpdateLogging(target)
	defer closeLog()
	log.Printf("update helper started: source=%q library=%q target=%q parent=%d service=%t", source, librarySource, target, parentPID, os.Getenv("DYNAPP_UPDATE_SERVICE") == "1")
	if source == "" || target == "" || parentPID <= 0 {
		log.Printf("update helper rejected: incomplete arguments")
		return errors.New("update helper arguments are incomplete")
	}
	if os.Getenv("DYNAPP_UPDATE_SERVICE") == "1" {
		log.Printf("stopping installed service")
		if err := stopUpdated(target); err != nil {
			log.Printf("DynApp Shell agent: could not stop service before update: %v", err)
		} else {
			log.Printf("installed service stop completed")
		}
	}
	log.Printf("waiting for parent process %d to exit", parentPID)
	if err := waitForProcessExit(parentPID, updateHelperWait); err != nil {
		log.Printf("parent process did not exit: %v", err)
		return err
	}
	log.Printf("parent process exited; replacing executable")
	backup, err := replaceInstallation(source, librarySource, target)
	if err != nil {
		log.Printf("executable replacement failed: %v", err)
		return err
	}
	log.Printf("executable replacement completed; backup=%q library=%q", backup.Binary, backup.LibraryTarget)
	if err := startUpdated(target); err != nil {
		log.Printf("DynApp Shell agent: installed update; restart deferred: %v", err)
	} else {
		log.Printf("updated agent restart command completed")
	}
	backup.discard()
	log.Printf("update helper completed")
	return nil
}

func configureUpdateLogging(target string) func() {
	path := strings.TrimSpace(os.Getenv("DYNAPP_UPDATE_LOG"))
	if path == "" {
		path = target + ".update.log"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		log.Printf("could not create update log directory %q: %v", filepath.Dir(path), err)
		return func() {}
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("could not open update log %q: %v", path, err)
		return func() {}
	}
	log.SetOutput(io.MultiWriter(bestEffortWriter{os.Stdout}, file))
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
	return func() { _ = file.Close() }
}

func startUpdatedAgent(target string) error {
	if os.Getenv("DYNAPP_UPDATE_SERVICE") == "1" {
		return controlUpdatedService(target, "start")
	}
	args := []string{}
	encoded := strings.TrimSpace(os.Getenv("DYNAPP_UPDATE_RESTART_ARGS"))
	if encoded != "" {
		data, err := base64.RawStdEncoding.DecodeString(encoded)
		if err != nil {
			return fmt.Errorf("decode restart arguments: %w", err)
		}
		if err := json.Unmarshal(data, &args); err != nil {
			return fmt.Errorf("decode restart arguments: %w", err)
		}
	}
	command := exec.Command(target, args...)
	command.Dir = filepath.Dir(target)
	command.Env = withoutEnv(os.Environ(), "DYNAPP_UPDATE_RESTART_ARGS")
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		return fmt.Errorf("start updated agent: %w", err)
	}
	return nil
}

func stopUpdatedService(target string) error {
	return controlUpdatedService(target, "stop")
}

func controlUpdatedService(target, action string) error {
	command := exec.Command(target, action)
	command.Dir = filepath.Dir(target)
	command.Env = withoutEnv(withoutEnv(os.Environ(), "DYNAPP_UPDATE_RESTART_ARGS"), "DYNAPP_UPDATE_SERVICE")
	output, err := command.CombinedOutput()
	log.Printf("service %s command: exitError=%v output=%q", action, err, strings.TrimSpace(string(output)))
	if err == nil {
		return nil
	}
	text := strings.ToLower(string(output) + err.Error())
	if action == "start" && (strings.Contains(text, "already loaded") || strings.Contains(text, "already started") || strings.Contains(text, "already running")) {
		return nil
	}
	if action == "stop" && (strings.Contains(text, "not loaded") || strings.Contains(text, "not installed") || strings.Contains(text, "not running") || strings.Contains(text, "could not find")) {
		return nil
	}
	return fmt.Errorf("%s updated service: %w: %s", action, err, strings.TrimSpace(string(output)))
}

func copyFile(source, target string, mode os.FileMode) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		return err
	}
	if err := output.Chmod(mode); err != nil {
		_ = output.Close()
		return err
	}
	if err := output.Sync(); err != nil {
		_ = output.Close()
		return err
	}
	return output.Close()
}

func withoutEnv(environment []string, name string) []string {
	prefix := name + "="
	result := make([]string, 0, len(environment))
	for _, value := range environment {
		if !strings.HasPrefix(value, prefix) {
			result = append(result, value)
		}
	}
	return result
}
