//go:build !windows

package proc

import (
	"os/exec"
	"syscall"
)

// ConfigureChild prepares a helper process the agent supervises: its own
// process group (so KillChild ends anything it spawned) and, on Linux, a
// parent-death signal so it never outlives the agent. For
// exec.CommandContext, set Cancel to call KillChild.
func ConfigureChild(command *exec.Cmd) {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Setpgid = true
	setParentDeathSignal(command.SysProcAttr)
}

// AttachChild finishes ConfigureChild after Start (Windows job objects);
// nothing to do on Unix.
func AttachChild(*exec.Cmd) {}

// KillChild resumes a stopped process group (a SIGSTOP-ed encoder would
// otherwise hold its resources) and kills it.
func KillChild(command *exec.Cmd) {
	if command == nil || command.Process == nil {
		return
	}
	pid := command.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGCONT)
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		_ = command.Process.Kill()
	}
}

// StartChild starts a helper in its own process group. The caller must Wait.
func StartChild(command *exec.Cmd) (func(), error) {
	ConfigureChild(command)
	stop := func() { KillChild(command) }
	if command.Cancel != nil {
		command.Cancel = func() error { stop(); return nil }
	}
	if err := command.Start(); err != nil {
		return nil, err
	}
	return stop, nil
}
