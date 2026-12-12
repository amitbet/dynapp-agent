//go:build !windows

package assistant

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// processGone reports whether pid has exited (a zombie whose parent was
// killed counts as gone; init reaps it).
func processGone(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	st := strings.TrimSpace(string(out))
	return err != nil || st == "" || strings.HasPrefix(st, "Z")
}
