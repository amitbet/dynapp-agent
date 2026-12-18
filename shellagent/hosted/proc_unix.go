//go:build !windows

package hosted

import (
	"os/exec"
	"syscall"
)

func hideToolWindow(*exec.Cmd) {}

// pauseProcess and resumeProcess throttle an HLS encoder that runs far ahead
// of its client.
func pauseProcess(command *exec.Cmd) {
	if command.Process != nil {
		_ = command.Process.Signal(syscall.SIGSTOP)
	}
}

func resumeProcess(command *exec.Cmd) {
	if command.Process != nil {
		_ = command.Process.Signal(syscall.SIGCONT)
	}
}
