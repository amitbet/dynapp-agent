package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitForUpdatedAgentSucceedsWhenHealthy(t *testing.T) {
	var calls atomic.Int32
	healthy := func(string) bool { return calls.Add(1) >= 3 }
	if err := waitForUpdatedAgent(make(chan error), "addr", 5*time.Second, healthy); err != nil {
		t.Fatal(err)
	}
}

func TestWaitForUpdatedAgentFailsWhenProcessExits(t *testing.T) {
	exited := make(chan error, 1)
	exited <- errors.New("exit status 1")
	if err := waitForUpdatedAgent(exited, "addr", 5*time.Second, func(string) bool { return false }); err == nil {
		t.Fatal("expected failure after the new agent exited")
	}
}

func TestWaitForUpdatedAgentTimesOut(t *testing.T) {
	if err := waitForUpdatedAgent(make(chan error), "addr", 50*time.Millisecond, func(string) bool { return false }); err == nil {
		t.Fatal("expected a timeout")
	}
}

func TestRestorePreviousExecutable(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "agent.exe")
	backup := executable + ".old-1"
	if err := os.WriteFile(executable, []byte("new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := restorePreviousExecutable(backup, executable); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil || string(data) != "old" {
		t.Fatalf("executable = %q, %v; want the previous agent", data, err)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("backup should be gone: %v", err)
	}
}

func TestRestorePreviousExecutableWhenNewOneIsMissing(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "agent.exe")
	backup := executable + ".old-1"
	if err := os.WriteFile(backup, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := restorePreviousExecutable(backup, executable); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(executable); string(data) != "old" {
		t.Fatalf("executable = %q, want the previous agent", data)
	}
}
