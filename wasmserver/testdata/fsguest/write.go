package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"sort"
	"syscall"
	"time"
)

// writeChecks writes, appends, renames and removes under dir, returning
// what happened ("" for success).
func writeChecks(dir string) map[string]any {
	out := map[string]any{}
	record := func(key string, err error) { out[key] = errText(err) }
	sub := path.Join(dir, "made", "deeper")
	record("mkdirAll", os.MkdirAll(sub, 0o755))
	record("write", os.WriteFile(path.Join(sub, "a.txt"), []byte("hello"), 0o644))
	f, err := os.OpenFile(path.Join(sub, "a.txt"), os.O_WRONLY|os.O_APPEND, 0)
	if err == nil {
		_, err = f.WriteString(" world")
		err = errors.Join(err, f.Sync(), f.Close())
	}
	record("append", err)
	_, err = os.OpenFile(path.Join(sub, "a.txt"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	out["exclExists"] = errors.Is(err, fs.ErrExist)
	f, err = os.OpenFile(path.Join(sub, "b.bin"), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err == nil {
		_, err = f.WriteAt([]byte("xyz"), 10)
		err = errors.Join(err, f.Truncate(5), f.Close())
	}
	record("pwriteTruncate", err)
	if info, err := os.Stat(path.Join(sub, "b.bin")); err == nil {
		out["bSize"] = info.Size()
	}
	record("rename", os.Rename(path.Join(sub, "a.txt"), path.Join(dir, "made", "moved.txt")))
	data, err := os.ReadFile(path.Join(dir, "made", "moved.txt"))
	record("readMoved", err)
	out["moved"] = string(data)
	record("chtimes", os.Chtimes(path.Join(dir, "made", "moved.txt"), testTime, testTime))
	record("chmod", os.Chmod(path.Join(dir, "made", "moved.txt"), 0o600))
	record("removeB", os.Remove(path.Join(sub, "b.bin")))
	record("rmdir", os.Remove(sub))
	record("symlink", os.Symlink("moved.txt", path.Join(dir, "made", "link")))
	entries, err := os.ReadDir(path.Join(dir, "made"))
	record("readDir", err)
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	out["names"] = names
	return out
}

// escapeChecks tries to write outside dir through `..`, a symlink
// ("escape", made by the test) and a rename's destination.
func escapeChecks(dir string) map[string]any {
	out := map[string]any{}
	_ = os.WriteFile(path.Join(dir, "inside.txt"), []byte("in"), 0o644)
	out["dotdot"] = errText(os.WriteFile(path.Join(dir, "..", "outside", "dotdot.txt"), []byte("x"), 0o644))
	out["viaLink"] = errText(os.WriteFile(path.Join(dir, "escape", "vialink.txt"), []byte("x"), 0o644))
	out["mkdirViaLink"] = errText(os.Mkdir(path.Join(dir, "escape", "newdir"), 0o755))
	out["renameDest"] = errText(os.Rename(path.Join(dir, "inside.txt"), path.Join(dir, "escape", "renamed.txt")))
	out["renameDotdot"] = errText(os.Rename(path.Join(dir, "inside.txt"), path.Join(dir, "..", "outside", "renamed.txt")))
	out["removeViaLink"] = errText(os.Remove(path.Join(dir, "escape", "secret.txt")))
	return out
}

// fill writes 64 KiB chunks to file until a write fails.
func fill(file string) map[string]any {
	f, err := os.Create(file)
	if err != nil {
		return map[string]any{"err": errText(err)}
	}
	defer f.Close()
	chunk := bytes.Repeat([]byte("q"), 64<<10)
	written := 0
	for written < 1<<30 {
		n, err := f.Write(chunk)
		written += n
		if err != nil {
			return map[string]any{"written": written, "err": errText(err), "enospc": errors.Is(err, syscall.ENOSPC)}
		}
	}
	return map[string]any{"written": written}
}

func writeMany(dir string, n, size int) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data := bytes.Repeat([]byte("b"), size)
	for i := 0; i < n; i++ {
		if err := os.WriteFile(path.Join(dir, fmt.Sprintf("f%05d.bin", i)), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

var testTime = time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
