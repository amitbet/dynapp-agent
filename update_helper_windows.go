//go:build windows

package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func detachUpdateHelper(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    true,
	}
}

func wrapHelperCommand(helperPath string, args []string) *exec.Cmd {
	return exec.Command(helperPath, args...)
}

// applySelfUpdate never launches a copy of the agent when it can avoid it:
// behavior-based antivirus (Bitdefender Advanced Threat Defense, for example)
// blocks an unsigned service that starts an unsigned copy of itself.
//
//   - Service with recovery actions set: replace the binary in place (Windows
//     allows renaming a running .exe) and exit with a failure code; the
//     Service Control Manager restarts the service from the new file.
//   - Per-user agent: replace in place and start the installed .exe itself.
//   - Service without recovery actions: the original helper route.
func (p *program) applySelfUpdate(_ context.Context, downloadedPath, version string) error {
	executable, err := installedExecutable()
	if err != nil {
		return err
	}
	if downloadedPath == executable {
		return fmt.Errorf("downloaded update has the same path as the running executable")
	}
	if p.serviceMode && !serviceRecoveryReady {
		return p.scheduleHelperUpdate(downloadedPath, executable, version)
	}
	return p.replaceInPlaceAndRestart(downloadedPath, executable, version)
}

func (p *program) replaceInPlaceAndRestart(downloadedPath, executable, version string) error {
	cleanupStaleUpdateArtifacts(filepath.Dir(downloadedPath), executable)
	preparedPath, err := prepareReplacement(downloadedPath, executable)
	if err != nil {
		return err
	}
	preparedLibrary, err := prepareLibraryReplacement(downloadedPath, executable)
	if err != nil {
		_ = os.Remove(preparedPath)
		return err
	}
	log.Printf("DynApp Shell agent: applying release %s in place", version)
	shutdownContext, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := p.server.Shutdown(shutdownContext); err != nil {
		_ = os.Remove(preparedPath)
		if preparedLibrary != "" {
			_ = os.Remove(preparedLibrary)
		}
		return fmt.Errorf("stop agent for update: %w", err)
	}
	// Windows allows renaming a loaded turbojpeg.dll as it does the .exe.
	backup, err := replaceInstallation(preparedPath, preparedLibrary, executable)
	if err != nil {
		// The listener is closed; exit so the service restarts the old binary.
		log.Printf("DynApp Shell agent: installing update %s failed: %v", version, err)
		osExit(1)
		return err
	}
	if p.serviceMode {
		log.Printf("DynApp Shell agent: exiting so Windows restarts the service on %s", version)
		osExit(1)
		return nil
	}
	// Nothing restarts a per-user agent, so this process stays until the new
	// one answers, and puts itself back if it does not.
	address := p.server.Address
	if address == "" {
		address = defaultAgentAddress
	}
	command, err := startDetachedCommand(executable, os.Args[1:])
	if err == nil {
		exited := make(chan error, 1)
		go func() { exited <- command.Wait() }()
		healthy := func(address string) bool { return agentHealthy(context.Background(), address) }
		if err = waitForUpdatedAgent(exited, address, updatedAgentStartTimeout, healthy); err == nil {
			osExit(0)
			return nil
		}
		_ = command.Process.Kill()
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
		}
		// Native app windows the new agent started run from the same file.
		stopProcessesAt(executable)
	}
	log.Printf("DynApp Shell agent: %s did not start (%v); restoring the previous agent", version, err)
	// The new binary may have cleared the attempt record before it failed;
	// keep the next hourly check from installing the same release again.
	p.server.RecordUpdateAttempt(version)
	if restoreErr := restorePreviousInstallation(backup, executable); restoreErr != nil {
		log.Printf("DynApp Shell agent: %v", restoreErr)
	} else if startErr := startDetached(executable, os.Args[1:]); startErr != nil {
		log.Printf("DynApp Shell agent: starting the previous agent failed: %v", startErr)
	}
	osExit(1)
	return err
}

// startDetached starts the installed agent with no console and no ties to
// this process.
func startDetached(executable string, args []string) error {
	command, err := startDetachedCommand(executable, args)
	if err != nil {
		return err
	}
	return command.Process.Release()
}

func startDetachedCommand(executable string, args []string) (*exec.Cmd, error) {
	command := exec.Command(executable, args...)
	command.Dir = filepath.Dir(executable)
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
	if err := command.Start(); err != nil {
		return nil, err
	}
	return command, nil
}

// restartIntoInstalled is for package-managed Linux installs; Windows agents
// replace themselves.
func (p *program) restartIntoInstalled(context.Context, string) error {
	return fmt.Errorf("restarting into a package-managed install is not supported on Windows")
}
