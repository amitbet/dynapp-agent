package fs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsCrossVolumeMove(t *testing.T) {
	sourceRoot, targetRoot := t.TempDir(), t.TempDir()
	move := moveAcrossVolumes
	if sourceDrive, targetDrive := os.Getenv("DYNAPP_TEST_MOVE_SOURCE"), os.Getenv("DYNAPP_TEST_MOVE_TARGET"); sourceDrive != "" && targetDrive != "" {
		sourceRoot = moveTempDir(t, sourceDrive)
		targetRoot = moveTempDir(t, targetDrive)
		move = func(source, target string) error {
			_, err := Call("move", []any{source, target}, nil)
			return err
		}
		probe := filepath.Join(sourceRoot, "probe")
		writeMoveTestFile(t, probe)
		if err := os.Rename(probe, filepath.Join(targetRoot, "probe")); !errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) {
			t.Fatalf("test requires separate volumes, rename returned %v", err)
		}
	}

	t.Run("nested folder", func(t *testing.T) {
		source := filepath.Join(sourceRoot, "Season 1")
		target := filepath.Join(targetRoot, "Season 1")
		if err := os.MkdirAll(filepath.Join(source, "nested", "empty"), 0o777); err != nil {
			t.Fatal(err)
		}
		writeMoveTestFile(t, filepath.Join(source, "nested", "episode.mkv"))
		if err := move(source, target); err != nil {
			t.Fatal(err)
		}
		assertMoveTestFile(t, filepath.Join(target, "nested", "episode.mkv"))
		if info, err := os.Stat(filepath.Join(target, "nested", "empty")); err != nil || !info.IsDir() {
			t.Fatalf("empty subfolder was not copied: %v", err)
		}
		if _, err := os.Lstat(source); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("source remains after move: %v", err)
		}
	})

	t.Run("file", func(t *testing.T) {
		source := filepath.Join(sourceRoot, "source.mkv")
		target := filepath.Join(targetRoot, "new name.mkv")
		writeMoveTestFile(t, source)
		if err := move(source, target); err != nil {
			t.Fatal(err)
		}
		assertMoveTestFile(t, target)
		if _, err := os.Lstat(source); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("source remains after move: %v", err)
		}
	})

	t.Run("existing destination", func(t *testing.T) {
		source := filepath.Join(sourceRoot, "conflict.mkv")
		target := filepath.Join(targetRoot, "conflict.mkv")
		writeMoveTestFile(t, source)
		if err := os.WriteFile(target, []byte("existing content"), 0o666); err != nil {
			t.Fatal(err)
		}
		if err := moveAcrossVolumes(source, target); !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected destination conflict, got %v", err)
		}
		assertMoveTestFile(t, source)
		if data, err := os.ReadFile(target); err != nil || string(data) != "existing content" {
			t.Fatalf("destination changed: %q, %v", data, err)
		}
	})

	t.Run("copy failure cleans staging and preserves source", func(t *testing.T) {
		source := filepath.Join(sourceRoot, "locked")
		target := filepath.Join(targetRoot, "locked")
		if err := os.Mkdir(source, 0o777); err != nil {
			t.Fatal(err)
		}
		first := filepath.Join(source, "first.mkv")
		locked := filepath.Join(source, "last.mkv")
		writeMoveTestFile(t, first)
		writeMoveTestFile(t, locked)
		name, err := windowsMovePath(locked)
		if err != nil {
			t.Fatal(err)
		}
		handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		moveErr := move(source, target)
		windows.CloseHandle(handle)
		if !errors.Is(moveErr, windows.ERROR_SHARING_VIOLATION) {
			t.Fatalf("expected sharing violation, got %v", moveErr)
		}
		assertMoveTestFile(t, first)
		assertMoveTestFile(t, locked)
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("incomplete destination was visible: %v", err)
		}
		if stages, err := filepath.Glob(filepath.Join(targetRoot, ".dynapp-move-*")); err != nil || len(stages) != 0 {
			t.Fatalf("leftover staging directories: %v, %v", stages, err)
		}
	})
}

func moveTempDir(t *testing.T, root string) string {
	t.Helper()
	path, err := os.MkdirTemp(root, "dynapp-move-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(path); err != nil {
			t.Error(err)
		}
	})
	return path
}

func writeMoveTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("file contents"), 0o666); err != nil {
		t.Fatal(err)
	}
}

func assertMoveTestFile(t *testing.T, path string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != "file contents" {
		t.Fatalf("reading %s: %q, %v", path, data, err)
	}
}
