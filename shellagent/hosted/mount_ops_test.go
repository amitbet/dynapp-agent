package hosted

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func mountOpsHost(t *testing.T, write bool, roots ...string) *hostAPI {
	t.Helper()
	dir := t.TempDir()
	h := &hostAPI{spec: writeSpec(t, write, 16), dataDir: filepath.Join(dir, "data"), log: newServerLog(filepath.Join(dir, "server.log")),
		config: func() map[string]any { return map[string]any{"folders": roots} }}
	t.Cleanup(func() { h.close(); h.log.Close() })
	return h
}

func TestMountLinkAndRename(t *testing.T) {
	base := t.TempDir()
	downloads, library := filepath.Join(base, "downloads"), filepath.Join(base, "library")
	for _, dir := range []string{downloads, filepath.Join(library, "Film")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	source, linked := filepath.Join(downloads, "a.mkv"), filepath.Join(library, "Film", "Film.mkv")
	if err := os.WriteFile(source, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := mountOpsHost(t, true, downloads, library)
	guest := func(p string) string { return guestMountPath(p, runtime.GOOS) }
	call := func(op, from, to string) *hostError {
		_, err := hostCall(t, h, op, map[string]any{"from": from, "to": to})
		return err
	}
	if err := call("fs.link", guest(source), guest(linked)); err != nil {
		t.Fatal(err)
	}
	a, _ := os.Stat(source)
	b, err := os.Stat(linked)
	if err != nil || !os.SameFile(a, b) {
		t.Fatalf("not a hard link: %v", err)
	}
	if err := call("fs.link", guest(source), guest(linked)); err == nil || err.Code != "AlreadyExists" {
		t.Fatalf("an existing target must be refused: %v", err)
	}
	moved := filepath.Join(library, "moved.mkv")
	if err := call("fs.rename", guest(source), guest(moved)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("the source stayed: %v", err)
	}
	for name, tc := range map[string]struct{ op, from, to, code string }{
		"missing source": {"fs.link", guest(source), guest(filepath.Join(library, "x")), "NotFound"},
		"missing folder": {"fs.link", guest(moved), guest(filepath.Join(library, "no", "x")), "NotFound"},
		"a folder":       {"fs.link", guest(filepath.Join(library, "Film")), guest(filepath.Join(library, "x")), "InvalidArgument"},
		"outside":        {"fs.link", guest(moved), guest(filepath.Join(base, "x")), "PermissionDenied"},
		"dot dot":        {"fs.rename", guest(moved), guest(library) + "/../x", "PermissionDenied"},
		"private folder": {"fs.link", guest(moved), "/data/x", "InvalidArgument"},
		"whole root":     {"fs.rename", guest(library), guest(filepath.Join(downloads, "x")), "InvalidArgument"},
		"relative":       {"fs.link", "a", "b", "InvalidArgument"},
	} {
		if err := call(tc.op, tc.from, tc.to); err == nil || err.Code != tc.code {
			t.Errorf("%s: %v, want %s", name, err, tc.code)
		}
	}

	readOnly := mountOpsHost(t, false, downloads, library)
	if _, err := hostCall(t, readOnly, "fs.link", map[string]any{"from": guest(moved), "to": guest(source)}); err == nil || err.Code != "PermissionDenied" {
		t.Fatalf("without write: %v", err)
	}
}

func TestMountOpsRefuseSymlinkEscapes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	root, outside := writeTree(t)
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "own"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	h := mountOpsHost(t, true, root)
	for _, pair := range [][2]string{{"/escape/secret.txt", "/stolen"}, {"/link", "/stolen"}, {"/own", "/escape/planted"}} {
		for _, op := range []string{"fs.link", "fs.rename"} {
			if _, err := hostCall(t, h, op, map[string]any{"from": root + pair[0], "to": root + pair[1]}); err == nil {
				t.Errorf("%s %v was allowed", op, pair)
			}
		}
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 1 {
		t.Fatalf("the outside folder changed: %v", entries)
	}
}

func TestMountSpace(t *testing.T) {
	root := t.TempDir()
	h := mountOpsHost(t, false, root)
	out, err := hostCall(t, h, "fs.space", map[string]any{"path": guestMountPath(root, runtime.GOOS)})
	if err != nil || out["totalBytes"].(float64) <= 0 || out["freeBytes"].(float64) > out["totalBytes"].(float64) {
		t.Fatalf("folder: %v %v", out, err)
	}
	if out, err = hostCall(t, h, "fs.space", map[string]any{"path": "/data"}); err != nil || out["totalBytes"].(float64) != 16<<20 {
		t.Fatalf("private folder: %v %v", out, err)
	}
	if _, err = hostCall(t, h, "fs.space", map[string]any{"path": "/"}); err == nil || err.Code != "PermissionDenied" {
		t.Fatalf("outside: %v", err)
	}
}
