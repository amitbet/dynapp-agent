//go:build !windows

package assistant

import (
	"os/exec"
	"syscall"
)

func configureCommand(*exec.Cmd) {}

// configureProcessTree starts the CLI in its own process group so cancel
// kills it together with any MCP/helper children.
func configureProcessTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}
