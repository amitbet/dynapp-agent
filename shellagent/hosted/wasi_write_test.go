package hosted

import (
	"archive/zip"
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

func writeSpec(tb testing.TB, write bool, diskMB int) *Spec {
	tb.Helper()
	files := perm(PermFiles, "configKey", "folders")
	if write {
		files["write"] = true
	}
	permissions := []any{files}
	if diskMB > 0 {
		permissions = append(permissions, perm(PermDisk, "quotaMB", float64(diskMB)))
	}
	spec, err := ParseSpec(map[string]any{
		"runtime": "wasm", "entry": "server.wasm",
		"provides":    []any{map[string]any{"api": "acme/items", "v": float64(1)}},
		"permissions": permissions,
		"config":      []any{map[string]any{"key": "folders", "type": "paths", "label": "Folders"}},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return spec
}

// newWriteSandbox starts the fs guest with spec on dataDir (kept across
// restarts by the caller).
func newWriteSandbox(tb testing.TB, spec *Spec, dataDir string, roots ...string) (*wasmSandbox, *hostAPI) {
	tb.Helper()
	logDir := tb.TempDir()
	host := &hostAPI{spec: spec, dataDir: dataDir, log: newServerLog(filepath.Join(logDir, "server.log")),
		config: func() map[string]any { return map[string]any{"folders": roots} }}
	built, err := newSandbox(spec, fsGuestModule(tb), host, 0)
	if err != nil {
		tb.Fatal(err)
	}
	sb := built.(*wasmSandbox)
	stop := func() { sb.Close(); host.close(); host.log.Close() }
	tb.Cleanup(stop)
	if err := sb.Start(); err != nil {
		tb.Fatal(err)
	}
	return sb, host
}

// writeTree makes base/{root,outside/secret.txt} with root/escape →
// outside, and returns root and outside.
func writeTree(t *testing.T) (string, string) {
	t.Helper()
	base := t.TempDir()
	root, outside := filepath.Join(base, "root"), filepath.Join(base, "outside")
	for _, dir := range []string{root, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600)
	return root, outside
}

func TestWritableMountsGuest(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	root, _ := writeTree(t)
	data := filepath.Join(t.TempDir(), "data")
	sb, _ := newWriteSandbox(t, writeSpec(t, true, 16), data, root)
	for _, target := range []struct{ guest, host string }{{"/data", filepath.Join(data, "disk")}, {guestMountPath(root, runtime.GOOS), root}} {
		got := guestGet(t, sb, "/write", map[string]string{"root": target.guest})
		for _, key := range []string{"mkdirAll", "write", "append", "pwriteTruncate", "rename", "readMoved", "chtimes", "chmod", "removeB", "rmdir", "readDir"} {
			if got[key] != "" {
				t.Errorf("%s %s: %v", target.guest, key, got[key])
			}
		}
		if got["exclExists"] != true || got["bSize"] != float64(5) || got["moved"] != "hello world" {
			t.Errorf("%s: %v", target.guest, got)
		}
		if !strings.Contains(strings.ToLower(fmt.Sprint(got["symlink"])), "not supported") || fmt.Sprint(got["names"]) != "[moved.txt]" {
			t.Errorf("%s: symlink %v, names %v", target.guest, got["symlink"], got["names"])
		}
		info, err := os.Stat(filepath.Join(target.host, "made", "moved.txt"))
		if err != nil || info.Size() != 11 || info.ModTime().Year() != 2020 {
			t.Fatalf("%s on the host: %v %v", target.guest, info, err)
		}
	}
	if info, _ := os.Stat(filepath.Join(data, "disk", "made", "moved.txt")); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("private files must be 0600, got %v", info.Mode().Perm())
	}

	// Without "write": true the root stays read-only.
	readOnly, _ := newWriteSandbox(t, writeSpec(t, false, 0), filepath.Join(t.TempDir(), "data"), root)
	got := guestGet(t, readOnly, "/write", map[string]string{"root": guestMountPath(root, runtime.GOOS)})
	if !strings.Contains(strings.ToLower(fmt.Sprint(got["mkdirAll"])), "read-only file system") {
		t.Fatalf("read-only root: %v", got)
	}
}

func TestWritableMountEscapes(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	root, outside := writeTree(t)
	data := filepath.Join(t.TempDir(), "data")
	sb, _ := newWriteSandbox(t, writeSpec(t, true, 16), data, root)
	_ = os.Symlink(outside, filepath.Join(root, "escape"))
	_ = os.Symlink(outside, filepath.Join(data, "disk", "escape"))
	for _, guest := range []string{"/data", guestMountPath(root, runtime.GOOS)} {
		got := guestGet(t, sb, "/escape", map[string]string{"root": guest})
		for key, value := range got {
			if value == "" {
				t.Errorf("%s: %s escaped the mount", guest, key)
			}
		}
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 1 {
		t.Fatalf("the outside folder changed: %v", entries)
	}
	for _, dir := range []string{root, filepath.Join(data, "disk")} {
		if _, err := os.Stat(filepath.Join(dir, "inside.txt")); err != nil {
			t.Fatalf("a refused rename moved the file: %v", err)
		}
	}
}

func TestRootFSWriteDirect(t *testing.T) {
	root, _ := writeTree(t)
	quota := &diskQuota{limit: 10 << 10}
	rfs := &rootFS{root: fileRoot{Path: root, real: root}, write: true, quota: quota}
	f, errno := rfs.OpenFile("a.bin", experimentalsys.O_WRONLY|experimentalsys.O_CREAT, 0o644)
	if errno != 0 {
		t.Fatal(errno)
	}
	if n, errno := f.Write(make([]byte, 4096)); errno != 0 || n != 4096 {
		t.Fatal(n, errno)
	}
	if used, _ := quota.usage(); used != 4096+diskEntryBytes {
		t.Fatalf("used %d", used)
	}
	if _, errno := f.Pwrite([]byte("x"), 20<<10); errno != errnoNoSpace {
		t.Fatalf("a sparse extension past the quota: %v", errno)
	}
	if errno := f.Truncate(1024); errno != 0 {
		t.Fatal(errno)
	}
	f.Close()
	if errno := rfs.Mkdir("d", 0o755); errno != 0 {
		t.Fatal(errno)
	}
	if errno := rfs.Rename("a.bin", "d/b.bin"); errno != 0 {
		t.Fatal(errno)
	}
	if errno := rfs.Rename("d/b.bin", "../out.bin"); errno == 0 {
		t.Fatal("rename left the root")
	}
	if errno := rfs.Unlink("d"); errno != experimentalsys.EISDIR {
		t.Fatalf("unlink dir %v", errno)
	}
	if errno := rfs.Rmdir("d"); errno != experimentalsys.ENOTEMPTY && errno != experimentalsys.EEXIST {
		t.Fatalf("rmdir non-empty %v", errno)
	}
	if errno := rfs.Unlink("d/b.bin"); errno != 0 {
		t.Fatal(errno)
	}
	if errno := rfs.Rmdir("d"); errno != 0 {
		t.Fatal(errno)
	}
	if used, _ := quota.usage(); used != 0 {
		t.Fatalf("used %d after removing everything", used)
	}
	if errno := rfs.Link("x", "y"); errno != experimentalsys.ENOTSUP {
		t.Fatalf("link %v", errno)
	}
	readOnly := &rootFS{root: rfs.root}
	if errno := readOnly.Mkdir("z", 0o755); errno != experimentalsys.EROFS {
		t.Fatalf("read-only mkdir %v", errno)
	}
}

func TestDiskQuotaENOSPC(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	data := filepath.Join(t.TempDir(), "data")
	sb, _ := newWriteSandbox(t, writeSpec(t, false, 1), data)
	got := guestGet(t, sb, "/fill", map[string]string{"p": "/data/big.bin"})
	if got["enospc"] != true || !strings.Contains(strings.ToLower(fmt.Sprint(got["err"])), "no space left") {
		t.Fatalf("fill: %v", got)
	}
	written := int64(got["written"].(float64))
	usage := guestGet(t, sb, "/usage", nil)
	if usage["quota"] != float64(1<<20) || int64(usage["used"].(float64)) != written+diskEntryBytes || written > 1<<20 {
		t.Fatalf("usage %v after writing %d", usage, written)
	}
	// Creating another file does not fit either.
	got = guestGet(t, sb, "/fill", map[string]string{"p": "/data/more.bin"})
	if got["enospc"] != true {
		t.Fatalf("second fill: %v", got)
	}
}

func TestDiskUsageAfterRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	data := filepath.Join(t.TempDir(), "data")
	spec := writeSpec(t, false, 16)
	first, firstHost := newWriteSandbox(t, spec, data)
	if got := guestGet(t, first, "/bench", map[string]string{"p": "/data/files", "n": "3", "size": "1000"}); got["err"] != "" {
		t.Fatal(got)
	}
	want := int64(3*(1000+diskEntryBytes) + diskEntryBytes)
	if usage := guestGet(t, first, "/usage", nil); int64(usage["used"].(float64)) != want {
		t.Fatalf("usage %v, want %d", usage, want)
	}
	first.Close()
	firstHost.close()
	// Changed while stopped: the next start measures again.
	_ = os.WriteFile(filepath.Join(data, "disk", "files", "extra.bin"), make([]byte, 5000), 0o600)
	_ = os.Remove(filepath.Join(data, "disk", "files", "f00000.bin"))
	second, _ := newWriteSandbox(t, spec, data)
	want += 5000 - 1000
	if usage := guestGet(t, second, "/usage", nil); int64(usage["used"].(float64)) != want {
		t.Fatalf("after restart %v, want %d", usage, want)
	}
}

func TestWriteManifest(t *testing.T) {
	writable, readOnly := writeSpec(t, true, 0), writeSpec(t, false, 0)
	if !writable.FilesWrite() || readOnly.FilesWrite() || readOnly.covers(writable) || !writable.covers(readOnly) {
		t.Fatal("adding write must pause automatic updates; removing it must not")
	}
	small, large := writeSpec(t, false, 100), writeSpec(t, false, 200)
	if small.DiskQuotaBytes() != 100<<20 || small.covers(large) || !large.covers(small) || readOnly.covers(small) {
		t.Fatal("adding server.disk or raising its quota must pause automatic updates")
	}
	spec, err := ParseSpec(map[string]any{"runtime": "wasm", "entry": "server.wasm", "provides": []any{map[string]any{"api": "acme/items", "v": float64(1)}},
		"permissions": []any{perm(PermDisk)}})
	if err != nil || spec.DiskQuotaBytes() != 1024<<20 {
		t.Fatalf("default quota: %v %v", err, spec)
	}
	for name, permission := range map[string]map[string]any{
		"js":           perm(PermDisk),
		"quota":        perm(PermDisk, "quotaMB", float64(70000)),
		"write on net": perm(PermStore, "write", true),
	} {
		runtimeName, entry := "wasm", "server.wasm"
		if name == "js" {
			runtimeName, entry = "js", "server.js"
		}
		if _, err := ParseSpec(map[string]any{"runtime": runtimeName, "entry": entry, "provides": []any{map[string]any{"api": "acme/items", "v": float64(1)}},
			"permissions": []any{permission}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// diskServer installs the fs guest with server.disk and a writable
// server.files on the public listener.
func diskServer(t *testing.T, customize ...func(server map[string]any)) (*Manager, func(path string, headers map[string]string) (int, string, string)) {
	t.Helper()
	manifest := publicManifest(0)
	server := manifest["server"].(map[string]any)
	server["runtime"], server["entry"], server["assets"] = "wasm", "server.wasm", []any{}
	server["requires"] = append(server["requires"].([]any), CapFSWrite, CapDiskV1)
	for _, p := range server["permissions"].([]any) {
		if p := p.(map[string]any); p["permission"] == PermFiles {
			p["write"] = true
		}
	}
	server["permissions"] = append(server["permissions"].([]any), perm(PermDisk, "quotaMB", float64(8)))
	for _, change := range customize {
		change(server)
	}
	dyner := newFakeDyner(t, manifest, string(fsGuestModule(t)))
	dyner.entry = "server.wasm"
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) { o.CallBudget = 5 * time.Second })
	if _, err := m.Install(context.Background(), "acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	fetch := func(path string, headers map[string]string) (int, string, string) {
		entry, _ := m.Status("acme/notes-server")
		response, body := get(t, fmt.Sprintf("http://127.0.0.1:%d%s", entry.PublicPort, path), headers)
		return response.StatusCode, string(body), response.Header.Get("Content-Range")
	}
	return m, fetch
}

func TestServeGuestPath(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	m, fetch := diskServer(t)
	media := t.TempDir()
	_ = os.WriteFile(filepath.Join(media, "clip.txt"), []byte("0123456789"), 0o600)
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{media}}); err != nil {
		t.Fatal(err)
	}
	if status, body, _ := fetch("/bench?p=/data/thumbs&n=1&size=100", nil); status != 200 || !strings.Contains(body, `"err":""`) {
		t.Fatalf("write: %d %s", status, body)
	}
	status, body, contentRange := fetch("/serve?g=/data/thumbs/f00000.bin", map[string]string{"Range": "bytes=10-19"})
	if status != 206 || body != "bbbbbbbbbb" || contentRange != "bytes 10-19/100" {
		t.Fatalf("range: %d %q %q", status, body, contentRange)
	}
	// guestPath wins over path.
	status, body, _ = fetch("/serve?g="+url.QueryEscape(guestMountPath(media, runtime.GOOS)+"/clip.txt")+"&p=/nowhere", nil)
	if status != 200 || body != "0123456789" {
		t.Fatalf("root guest path: %d %q", status, body)
	}
	for _, outside := range []string{"/etc/hosts", "/data/../etc/hosts", "/dataX/thumbs/f00000.bin", "relative/x"} {
		if status, body, _ := fetch("/serve?g="+url.QueryEscape(outside), nil); status != 403 && status != 400 {
			t.Errorf("%s: %d %s", outside, status, body)
		}
	}
	if status, _, _ := fetch("/serve?g=/data/thumbs/missing.bin", nil); status != 404 {
		t.Errorf("missing: %d", status)
	}
	if status, _, _ := fetch("/serve?g=/data/thumbs", nil); status != 400 {
		t.Errorf("folder: %d", status)
	}
	// An identity precondition: served while the file is the one the
	// guest checked, refused once it was replaced in between.
	if status, body, _ := fetch("/servechecked?g=/data/thumbs/f00000.bin", nil); status != 200 || len(body) != 100 {
		t.Fatalf("checked: %d %q", status, body)
	}
	status, body, _ = fetch("/servechecked?g=/data/thumbs/f00000.bin&replace=1", nil)
	if status != 503 || strings.Contains(body, "replaced!") || !strings.Contains(body, "changed") {
		t.Fatalf("replaced after the check: %d %q", status, body)
	}
}

// TestDiskSnapshots: backups leave data/disk out, and a restore keeps it.
func TestDiskSnapshots(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	m, fetch := diskServer(t)
	if status, body, _ := fetch("/bench?p=/data/cache&n=2&size=10", nil); status != 200 || !strings.Contains(body, `"err":""`) {
		t.Fatalf("write: %d %s", status, body)
	}
	snap, err := m.Backup("acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	s, _ := m.get("acme/notes-server")
	archive, err := zip.OpenReader(filepath.Join(s.snapshotDir(), snap.ID+".zip"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range archive.File {
		if strings.HasPrefix(file.Name, "disk/") {
			t.Fatalf("snapshot contains %s", file.Name)
		}
	}
	archive.Close()
	if _, err := m.Restore("acme/notes-server", snap.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "data", "disk", "cache", "f00001.bin")); err != nil {
		t.Fatalf("restore dropped the disk folder: %v", err)
	}
	if status, body, _ := fetch("/usage", nil); status != 200 || !strings.Contains(body, fmt.Sprintf(`"used":%d`, 2*(10+diskEntryBytes)+diskEntryBytes)) {
		t.Fatalf("usage after restore: %s", body)
	}
}

// BenchmarkDiskWrite writes 2000 files of 50 KB through /data per op.
func BenchmarkDiskWrite(b *testing.B) {
	sb, _ := newWriteSandbox(b, writeSpec(b, false, 1024), filepath.Join(b.TempDir(), "data"))
	sb.budget, sb.wallLimit = time.Minute, time.Minute
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := guestGet(b, sb, "/bench", map[string]string{"p": "/data/bench", "n": "2000", "size": "51200"}); got["err"] != "" {
			b.Fatal(got)
		}
	}
}

// TestDiskQuotaConcurrent writes from several mounts (as separate
// runtimes do) sharing one quota: usage stays exact and never passes it.
func TestDiskQuotaConcurrent(t *testing.T) {
	dir := t.TempDir()
	quota := &diskQuota{limit: 64 << 10}
	done := make(chan int, 8)
	for worker := 0; worker < 8; worker++ {
		go func() {
			rfs := &rootFS{root: fileRoot{Path: dir, real: dir}, write: true, quota: quota}
			written := 0
			f, errno := rfs.OpenFile(fmt.Sprintf("w%d", worker), experimentalsys.O_WRONLY|experimentalsys.O_CREAT, 0o644)
			if errno == 0 {
				for {
					n, errno := f.Write(make([]byte, 1000))
					written += n
					if errno != 0 {
						break
					}
				}
				f.Close()
			}
			done <- written
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	measured, err := diskUsage(dir)
	used, limit := quota.usage()
	if err != nil || used != measured || used > limit || limit-used >= 1000 {
		t.Fatalf("used %d, measured %d, limit %d (%v)", used, measured, limit, err)
	}
}

// TestRenameOntoSelfKeepsQuota renames a file onto itself and, on a
// case-insensitive file system, onto a case-only alias: neither frees
// space, so neither may lower the usage.
func TestRenameOntoSelfKeepsQuota(t *testing.T) {
	dir := t.TempDir()
	quota := &diskQuota{limit: 1 << 20}
	rfs := &rootFS{root: fileRoot{Path: dir, real: dir}, write: true, quota: quota}
	f, errno := rfs.OpenFile("file.bin", experimentalsys.O_WRONLY|experimentalsys.O_CREAT, 0o644)
	if errno != 0 {
		t.Fatal(errno)
	}
	if _, errno := f.Write(make([]byte, 4096)); errno != 0 {
		t.Fatal(errno)
	}
	f.Close()
	want := int64(4096 + diskEntryBytes)
	for i := 0; i < 3; i++ {
		if errno := rfs.Rename("file.bin", "file.bin"); errno != 0 {
			t.Fatal(errno)
		}
		if used, _ := quota.usage(); used != want {
			t.Fatalf("rename onto itself: used %d, want %d", used, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "FILE.BIN")); err != nil {
		t.Log("case-sensitive file system: skipping the case-only rename")
		return
	}
	for i, name := range []string{"FILE.bin", "File.Bin", "file.bin"} {
		from := []string{"file.bin", "FILE.bin", "File.Bin"}[i]
		if errno := rfs.Rename(from, name); errno != 0 {
			t.Fatal(errno)
		}
		if used, _ := quota.usage(); used != want {
			t.Fatalf("case-only rename %s → %s: used %d, want %d", from, name, used, want)
		}
	}
	if measured, err := diskUsage(dir); err != nil || measured != want {
		t.Fatalf("measured %d (%v), want %d", measured, err, want)
	}
}

// TestDiskQuotaOpenUnlinked removes and replaces files the guest still
// has open: their blocks stay in use until the last close, so they stay
// charged (and keep charging growth) until then.
func TestDiskQuotaOpenUnlinked(t *testing.T) {
	dir := t.TempDir()
	quota := &diskQuota{limit: 64 << 10}
	rfs := &rootFS{root: fileRoot{Path: dir, real: dir}, write: true, quota: quota}
	used := func() int64 { u, _ := quota.usage(); return u }
	create := func(name string, size int) experimentalsys.File {
		t.Helper()
		f, errno := rfs.OpenFile(name, experimentalsys.O_RDWR|experimentalsys.O_CREAT, 0o644)
		if errno != 0 {
			t.Fatal(errno)
		}
		if size > 0 {
			if _, errno := f.Write(make([]byte, size)); errno != 0 {
				t.Fatal(errno)
			}
		}
		return f
	}

	// Open, write, unlink, keep writing: never past the quota.
	f := create("a.bin", 16<<10)
	if errno := rfs.Unlink("a.bin"); errno != 0 {
		t.Fatal(errno)
	}
	if got := used(); got != 16<<10+diskEntryBytes {
		t.Fatalf("unlinked while open: used %d", got)
	}
	written := 16 << 10
	for {
		n, errno := f.Write(make([]byte, 4096))
		written += n
		if errno != 0 {
			if errno != errnoNoSpace {
				t.Fatal(errno)
			}
			break
		}
	}
	if got, _ := quota.usage(); got > quota.limit || int64(written)+diskEntryBytes != got {
		t.Fatalf("wrote %d to an unlinked file, used %d of %d", written, got, quota.limit)
	}
	// A second descriptor (read-only) keeps it charged past the first close.
	g := create("b.bin", 1024)
	r, errno := rfs.OpenFile("b.bin", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	f.Close()
	if got := used(); got != 1024+diskEntryBytes {
		t.Fatalf("after closing the unlinked file: used %d", got)
	}
	if errno := rfs.Unlink("b.bin"); errno != 0 {
		t.Fatal(errno)
	}
	g.Close()
	if got := used(); got != 1024+diskEntryBytes {
		t.Fatalf("one descriptor still open: used %d", got)
	}
	r.Close()
	if got := used(); got != 0 {
		t.Fatalf("all closed: used %d", got)
	}

	// Replacing an open destination by rename keeps the old file charged.
	dst := create("dst.bin", 8<<10)
	src := create("src.bin", 2<<10)
	src.Close()
	if errno := rfs.Rename("src.bin", "dst.bin"); errno != 0 {
		t.Fatal(errno)
	}
	if got := used(); got != 10<<10+2*diskEntryBytes {
		t.Fatalf("replaced while open: used %d", got)
	}
	dst.Close()
	if got := used(); got != 2<<10+diskEntryBytes {
		t.Fatalf("replaced file closed: used %d", got)
	}
	// A new file at a removed path is tracked on its own.
	again := create("dst2.bin", 10)
	if errno := rfs.Unlink("dst.bin"); errno != 0 {
		t.Fatal(errno)
	}
	again.Close()
	if errno := rfs.Unlink("dst2.bin"); errno != 0 {
		t.Fatal(errno)
	}
	if got, err := diskUsage(dir); err != nil || got != 0 || used() != 0 {
		t.Fatalf("measured %d (%v), used %d", got, err, used())
	}
	if len(quota.open) != 0 {
		t.Fatalf("open files left: %v", quota.open)
	}
}

// TestDiskQuotaReservation: bytes reserved for a host writer are not
// available to the guest's writes until given back.
func TestDiskQuotaReservation(t *testing.T) {
	dir := t.TempDir()
	quota := &diskQuota{limit: 64 << 10}
	rfs := &rootFS{root: fileRoot{Path: dir, real: dir}, write: true, quota: quota}
	if got := quota.reserve(60 << 10); got != 60<<10 {
		t.Fatalf("reserved %d", got)
	}
	if got := quota.reserve(60 << 10); got != 4<<10 {
		t.Fatalf("a second reservation got %d, want the rest", got)
	}
	quota.unreserve(4 << 10)
	f, errno := rfs.OpenFile("a.bin", experimentalsys.O_WRONLY|experimentalsys.O_CREAT, 0o644)
	if errno != 0 {
		t.Fatal(errno)
	}
	defer f.Close()
	if _, errno := f.Write(make([]byte, 8<<10)); errno != errnoNoSpace {
		t.Fatalf("a write into reserved space: %v", errno)
	}
	if _, errno := f.Write(make([]byte, 2<<10)); errno != 0 {
		t.Fatalf("a write that fits beside the reservation: %v", errno)
	}
	quota.unreserve(60 << 10)
	if _, errno := f.Write(make([]byte, 8<<10)); errno != 0 {
		t.Fatalf("after the reservation is given back: %v", errno)
	}
	if quota.reserve(1<<20) != quota.limit-(10<<10+diskEntryBytes) {
		t.Fatal("reserve ignores usage")
	}
}
