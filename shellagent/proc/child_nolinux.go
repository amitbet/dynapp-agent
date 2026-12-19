//go:build !windows && !linux

package proc

import "syscall"

// Only Linux has a parent-death signal. Elsewhere the agent kills children
// on shutdown, and helpers that write into agent-owned folders fail once a
// restarted agent clears them.
func setParentDeathSignal(*syscall.SysProcAttr) {}
