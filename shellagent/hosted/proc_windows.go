//go:build windows

package hosted

import "os/exec"

// pauseProcess and resumeProcess throttle an HLS encoder that runs far ahead
// of its client. Windows has no portable stop signal, so they do nothing.
func pauseProcess(*exec.Cmd)  {}
func resumeProcess(*exec.Cmd) {}

const openNonblock = 0
