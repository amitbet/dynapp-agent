//go:build windows

package hosted

import (
	"os/exec"
	"syscall"
)

func hideToolWindow(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}

// pauseProcess and resumeProcess throttle an HLS encoder that runs far ahead
// of its client. Windows has no portable stop signal, so they do nothing.
func pauseProcess(*exec.Cmd)  {}
func resumeProcess(*exec.Cmd) {}
