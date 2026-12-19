//go:build !windows

package proc

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// KillChild ends the whole process group, including a stopped process.
func TestKillChildKillsGroup(t *testing.T) {
	command := exec.Command("sh", "-c", "sleep 30 & echo $!; wait")
	ConfigureChild(command)
	out, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	AttachChild(command)
	buffer := make([]byte, 32)
	n, _ := out.Read(buffer)
	grandchild, err := strconv.Atoi(strings.TrimSpace(string(buffer[:n])))
	if err != nil {
		t.Fatalf("pid %q", buffer[:n])
	}
	_ = syscall.Kill(command.Process.Pid, syscall.SIGSTOP)
	KillChild(command)
	_ = command.Wait()
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(grandchild, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if syscall.Kill(grandchild, 0) == nil {
		t.Fatal("the grandchild survived")
	}
}
