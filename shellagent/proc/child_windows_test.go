package proc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Model a package-manager shim. Its worker inherits stderr, so Cmd.Wait
// also depends on the worker going away when the launcher exits.
func TestMediaLauncher(t *testing.T) {
	switch os.Getenv("DYNAPP_TEST_LAUNCHER_ROLE") {
	case "worker":
		time.Sleep(30 * time.Second)
		return
	case "launcher":
		worker := exec.Command(os.Args[0], "-test.run=^TestMediaLauncher$")
		worker.Env = append(os.Environ(), "DYNAPP_TEST_LAUNCHER_ROLE=worker")
		worker.Stderr = os.Stderr
		if err := worker.Start(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv("DYNAPP_TEST_WORKER_PID"), []byte(strconv.Itoa(worker.Process.Pid)), 0600); err != nil {
			t.Fatal(err)
		}
		_, _ = os.Stdin.Read(make([]byte, 1))
		return
	}
	for _, mode := range []string{"stop", "cancel", "launcher-exit"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "pid")
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMediaLauncher$")
			cmd.Env = append(os.Environ(), "DYNAPP_TEST_LAUNCHER_ROLE=launcher", "DYNAPP_TEST_WORKER_PID="+path)
			cmd.Stderr = &bytes.Buffer{}
			input, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			stop, err := StartChild(cmd)
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			var pid int
			for pid == 0 {
				data, _ := os.ReadFile(path)
				pid, _ = strconv.Atoi(string(data))
				select {
				case err := <-done:
					t.Fatalf("launcher exited early: %v, %s", err, cmd.Stderr)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(10 * time.Millisecond):
				}
			}
			worker, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
			if err != nil {
				t.Fatal(err)
			}
			defer windows.CloseHandle(worker)
			defer windows.TerminateProcess(worker, 1)
			switch mode {
			case "stop":
				stop()
				stop()
			case "cancel":
				cancel()
			case "launcher-exit":
				input.Close()
			}
			if status, err := windows.WaitForSingleObject(worker, 5000); err != nil || status != windows.WAIT_OBJECT_0 {
				t.Fatalf("worker survived: %v, %v", status, err)
			}
			select {
			case err := <-done:
				if mode == "launcher-exit" && err != nil {
					t.Fatal(fmt.Errorf("launcher: %w", err))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("launcher did not release pipes")
			}
		})
	}
}
