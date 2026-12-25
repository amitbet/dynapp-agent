package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

var fsGuestWasm struct {
	once sync.Once
	code []byte
	err  error
}

// fsGuestModule builds wasmserver/testdata/fsguest once per test run.
func fsGuestModule(tb testing.TB) []byte {
	tb.Helper()
	fsGuestWasm.once.Do(func() {
		goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
		if _, err := os.Stat(goTool); err != nil {
			goTool = "go"
		}
		dir, err := os.MkdirTemp("", "dynapp-fsguest-")
		if err != nil {
			fsGuestWasm.err = err
			return
		}
		defer os.RemoveAll(dir)
		output := filepath.Join(dir, "server.wasm")
		command := exec.Command(goTool, "build", "-buildmode=c-shared", "-o", output, "./testdata/fsguest")
		command.Dir = filepath.Join("..", "..", "wasmserver")
		command.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
		if out, err := command.CombinedOutput(); err != nil {
			fsGuestWasm.err = fmt.Errorf("building the fs guest: %v\n%s", err, out)
			return
		}
		fsGuestWasm.code, fsGuestWasm.err = os.ReadFile(output)
	})
	if fsGuestWasm.err != nil {
		tb.Fatal(fsGuestWasm.err)
	}
	return fsGuestWasm.code
}

func filesSpec(tb testing.TB, runtimeName string, watch bool) *Spec {
	tb.Helper()
	files := perm(PermFiles, "configKey", "folders")
	if watch {
		files["watch"] = true
	}
	spec, err := ParseSpec(map[string]any{
		"runtime":     runtimeName,
		"entry":       map[string]string{"wasm": "server.wasm", "js": "server.js"}[runtimeName],
		"provides":    []any{map[string]any{"api": "acme/items", "v": float64(1)}},
		"permissions": []any{files},
		"config":      []any{map[string]any{"key": "folders", "type": "paths", "label": "Folders"}},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return spec
}

func newFilesSandbox(tb testing.TB, code []byte, roots ...string) (*wasmSandbox, *hostAPI) {
	tb.Helper()
	dir := tb.TempDir()
	spec := filesSpec(tb, "wasm", false)
	host := &hostAPI{spec: spec, dataDir: filepath.Join(dir, "data"), log: newServerLog(filepath.Join(dir, "server.log")),
		config: func() map[string]any { return map[string]any{"folders": roots} }}
	built, err := newSandbox(spec, code, host, 0)
	if err != nil {
		tb.Fatal(err)
	}
	sb := built.(*wasmSandbox)
	tb.Cleanup(func() { sb.Close(); host.close(); host.log.Close() })
	if err := sb.Start(); err != nil {
		tb.Fatal(err)
	}
	return sb, host
}

func guestGet(tb testing.TB, sb sandbox, path string, query map[string]string) map[string]any {
	tb.Helper()
	request := map[string]any{"method": "GET", "path": path, "query": query, "headers": map[string]string{}}
	raw, err := sb.Call("handle", map[string]any{"req": request, "ctx": map[string]any{"user": map[string]any{"sub": "u"}, "api": "acme/items", "requestId": "r"}})
	if err != nil {
		tb.Fatalf("%s: %v", path, err)
	}
	var response struct {
		Status int            `json:"status"`
		JSON   map[string]any `json:"json"`
		Body   string         `json:"body"`
	}
	if err := json.Unmarshal(raw, &response); err != nil || response.JSON == nil {
		tb.Fatalf("%s: %s", path, raw)
	}
	return response.JSON
}

// mountTree builds root/{sub/hello.txt, escape→outside, secret-link→outside
// file, inner-link→sub/hello.txt} and outside/secret.txt.
func mountTree(t *testing.T) (root string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{filepath.Join(root, "sub"), outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(root, "sub", "hello.txt"), []byte("hello"), 0o644)
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644)
	if runtime.GOOS != "windows" {
		_ = os.Symlink(outside, filepath.Join(root, "escape"))
		_ = os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "secret-link"))
		_ = os.Symlink(filepath.Join("sub", "hello.txt"), filepath.Join(root, "inner-link"))
	}
	return root
}

func TestWasiMountGuest(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	root := mountTree(t)
	sb, _ := newFilesSandbox(t, fsGuestModule(t), root)

	got := guestGet(t, sb, "/walk", map[string]string{"root": root})
	walked := []string{}
	for _, item := range got["walked"].([]any) {
		walked = append(walked, item.(string))
	}
	want := []string{".:dir", "escape:link", "inner-link:link", "secret-link:link", "sub:dir", "sub/hello.txt:file"}
	if !slices.Equal(walked, want) || got["walkErr"] != "" {
		t.Fatalf("walk %v (%v), want %v", walked, got["walkErr"], want)
	}
	if got["hello"] != "hello" || got["readErr"] != "" || got["size"].(float64) != 5 || got["statErr"] != "" {
		t.Fatalf("read %v", got)
	}
	if got["inRootLink"] != "" {
		t.Fatalf("a symlink inside the root must work: %v", got["inRootLink"])
	}
	for _, key := range []string{"writeErr", "appendErr", "removeErr", "mkdirErr", "renameErr"} {
		if !strings.Contains(strings.ToLower(got[key].(string)), "read-only file system") {
			t.Errorf("%s = %q, want a read-only error", key, got[key])
		}
	}
	for _, key := range []string{"escapeErr", "escapeFileErr", "dotdotErr"} {
		if got[key] == "" {
			t.Errorf("%s: escaping the root must fail", key)
		}
	}
	if names := fmt.Sprint(got["names"]); names != "[escape inner-link secret-link sub]" || got["readDirErr"] != "" {
		t.Fatalf("ReadDir %v %v", names, got["readDirErr"])
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); err == nil {
		t.Fatal("the guest created a file")
	}
	if data, _ := os.ReadFile(filepath.Join(root, "sub", "hello.txt")); string(data) != "hello" {
		t.Fatal("the guest changed a file")
	}
}

func TestWasiMountRootsAndGuestPath(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	root := mountTree(t)
	sb, host := newFilesSandbox(t, fsGuestModule(t), root, filepath.Join(root, "missing"))
	raw := guestGet(t, sb, "/readfile", map[string]string{"p": path.Join(guestMountPath(root, runtime.GOOS), "sub", "hello.txt")})
	if raw["size"].(float64) != 5 {
		t.Fatalf("readfile %v", raw)
	}
	result, err := host.fsOp("fs.roots", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	roots := result.([]fileRoot)
	if len(roots) != 1 || roots[0].GuestPath != guestMountPath(root, runtime.GOOS) {
		t.Fatalf("roots %+v", roots)
	}
	data, _ := json.Marshal(roots)
	if !bytes.Contains(data, []byte(`"guestPath"`)) {
		t.Fatalf("fs.roots JSON lacks guestPath: %s", data)
	}
}

func TestGuestMountPath(t *testing.T) {
	cases := []struct{ goos, host, want string }{
		{"linux", "/srv/photos/", "/srv/photos"},
		{"darwin", "/Volumes/My Disk/Pictures", "/Volumes/My Disk/Pictures"},
		{"windows", `C:\Photos`, "/c/Photos"},
		{"windows", `d:\Media\TV Shows\`, "/d/Media/TV Shows"},
		{"windows", `E:\`, "/e"},
		{"windows", `\\nas\media\tv`, "/unc/nas/media/tv"},
	}
	for _, c := range cases {
		if got := guestMountPath(c.host, c.goos); got != c.want {
			t.Errorf("guestMountPath(%q, %s) = %q, want %q", c.host, c.goos, got, c.want)
		}
	}
}

// TestRootFSDirect covers the sys.FS contract without a guest: flags,
// write refusals, escapes and directory reads.
func TestRootFSDirect(t *testing.T) {
	root := mountTree(t)
	real, _ := filepath.EvalSymlinks(root)
	rfs := &rootFS{root: fileRoot{Path: root, real: real}}
	for _, flag := range []experimentalsys.Oflag{experimentalsys.O_WRONLY, experimentalsys.O_RDWR, experimentalsys.O_CREAT,
		experimentalsys.O_TRUNC, experimentalsys.O_APPEND} {
		if _, errno := rfs.OpenFile("sub/hello.txt", flag, 0); errno != experimentalsys.EROFS {
			t.Errorf("flag %v: errno %v", flag, errno)
		}
	}
	for name, errno := range map[string]experimentalsys.Errno{
		"mkdir":   rfs.Mkdir("x", 0o755),
		"rename":  rfs.Rename("sub/hello.txt", "x"),
		"unlink":  rfs.Unlink("sub/hello.txt"),
		"rmdir":   rfs.Rmdir("sub"),
		"link":    rfs.Link("sub/hello.txt", "x"),
		"symlink": rfs.Symlink("sub/hello.txt", "x"),
		"chmod":   rfs.Chmod("sub/hello.txt", 0o600),
		"utimens": rfs.Utimens("sub/hello.txt", 0, 0),
	} {
		if errno != experimentalsys.EROFS {
			t.Errorf("%s: %v", name, errno)
		}
	}
	if _, errno := rfs.OpenFile("../outside/secret.txt", experimentalsys.O_RDONLY, 0); errno == 0 {
		t.Error("`..` left the root")
	}
	if _, errno := rfs.OpenFile("sub/hello.txt", experimentalsys.O_DIRECTORY, 0); errno != experimentalsys.ENOTDIR {
		t.Errorf("O_DIRECTORY on a file: %v", errno)
	}
	file, errno := rfs.OpenFile("sub/hello.txt", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	buf := make([]byte, 3)
	if n, errno := file.Pread(buf, 2); errno != 0 || string(buf[:n]) != "llo" {
		t.Fatalf("pread %q %v", buf[:n], errno)
	}
	if _, errno := file.Write([]byte("x")); errno != experimentalsys.EBADF {
		t.Fatalf("write %v", errno)
	}
	if st, errno := file.Stat(); errno != 0 || st.Size != 5 || (runtime.GOOS != "windows" && st.Ino == 0) {
		t.Fatalf("stat %+v %v", st, errno)
	}
	file.Close()
	dir, errno := rfs.OpenFile(".", experimentalsys.O_RDONLY|experimentalsys.O_DIRECTORY, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	defer dir.Close()
	first, _ := dir.Readdir(-1)
	if _, errno := dir.Seek(0, 0); errno != 0 {
		t.Fatal(errno)
	}
	again, _ := dir.Readdir(-1)
	if len(first) == 0 || len(first) != len(again) {
		t.Fatalf("rewind: %d then %d", len(first), len(again))
	}
	for _, entry := range first {
		if entry.Name == "sub" && entry.Type != fs.ModeDir || entry.Name == "escape" && entry.Type != fs.ModeSymlink {
			t.Fatalf("dirent %v", entry.String())
		}
	}
	if runtime.GOOS != "windows" {
		if _, errno := rfs.OpenFile("escape/secret.txt", experimentalsys.O_RDONLY, 0); errno != experimentalsys.EACCES {
			t.Fatalf("symlink escape: %v", errno)
		}
		if st, errno := rfs.Lstat("escape"); errno != 0 || st.Mode&fs.ModeSymlink == 0 {
			t.Fatalf("lstat link %v", errno)
		}
		if _, errno := rfs.OpenFile("inner-link", experimentalsys.O_RDONLY|experimentalsys.O_NOFOLLOW, 0); errno != experimentalsys.ELOOP {
			t.Fatalf("O_NOFOLLOW %v", errno)
		}
	}
}

// TestWasiMountsFollowConfig changes the folder list of a running server
// and checks that the runtime restarted with the new mount.
func TestWasiMountsFollowConfig(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	code := fsGuestModule(t)
	manifest := publicManifest(0)
	server := manifest["server"].(map[string]any)
	server["runtime"], server["entry"], server["assets"] = "wasm", "server.wasm", []any{}
	server["requires"] = append(server["requires"].([]any), CapFSWasi)
	dyner := newFakeDyner(t, manifest, string(code))
	dyner.entry = "server.wasm"
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) { o.CallBudget = 5 * time.Second })
	if _, err := m.Install(context.Background(), "acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	first, second := t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(first, "a.txt"), []byte("aaaa"), 0o600)
	_ = os.WriteFile(filepath.Join(second, "b.txt"), []byte("bb"), 0o600)
	read := func(p string) (int, string) {
		entry, _ := m.Status("acme/notes-server")
		response, body := get(t, fmt.Sprintf("http://127.0.0.1:%d/readfile?p=%s", entry.PublicPort, url.QueryEscape(guestMountPath(p, runtime.GOOS))), nil)
		return response.StatusCode, string(body)
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{first}}); err != nil {
		t.Fatal(err)
	}
	if status, body := read(filepath.Join(first, "a.txt")); status != 200 || !strings.Contains(body, `"size":4`) {
		t.Fatalf("first root: %d %s", status, body)
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{second}}); err != nil {
		t.Fatal(err)
	}
	if status, body := read(filepath.Join(second, "b.txt")); status != 200 || !strings.Contains(body, `"size":2`) {
		t.Fatalf("second root: %d %s", status, body)
	}
	if status, _ := read(filepath.Join(first, "a.txt")); status == 200 {
		t.Fatal("the old root is still mounted")
	}
}

// Benchmarks: a 20 MB file through the mount (os.ReadFile) vs fs.read in
// 1 MiB chunks, and os.ReadDir of 5000 entries vs fs.list. The fs.read
// side is slow (seconds): decoding each 1.4 MB JSON/base64 reply inside the
// Go guest dominates. Run with -benchtime 3x.
func benchFiles(b testing.TB) (*wasmSandbox, string) {
	root := b.TempDir()
	data := make([]byte, 20<<20)
	for i := range data {
		data[i] = byte(i * 31)
	}
	if err := os.WriteFile(filepath.Join(root, "big.bin"), data, 0o600); err != nil {
		b.Fatal(err)
	}
	many := filepath.Join(root, "many")
	_ = os.Mkdir(many, 0o755)
	for i := 0; i < 5000; i++ {
		_ = os.WriteFile(filepath.Join(many, fmt.Sprintf("f%05d.txt", i)), nil, 0o600)
	}
	sb, _ := newFilesSandbox(b, fsGuestModule(b), root)
	sb.wallLimit, sb.budget = time.Minute, time.Minute
	want := float64(crc32.ChecksumIEEE(data))
	if got := guestGet(b, sb, "/readfile", map[string]string{"p": filepath.ToSlash(filepath.Join(root, "big.bin"))}); got["crc"] != want {
		b.Fatalf("crc %v", got)
	}
	return sb, root
}

func BenchmarkWasiMount(b *testing.B) {
	sb, root := benchFiles(b)
	big := filepath.ToSlash(filepath.Join(root, "big.bin"))
	many := filepath.ToSlash(filepath.Join(root, "many"))
	run := func(name, route, p, key string, want float64) {
		b.Run(name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if got := guestGet(b, sb, route, map[string]string{"p": p}); got[key] != want {
					b.Fatalf("%s: %v", route, got)
				}
			}
		})
	}
	run("ReadFile20MB/wasi", "/readfile", big, "size", 20<<20)
	run("ReadFile20MB/fs.read", "/readchunks", big, "size", 20<<20)
	run("ReadDir5000/wasi", "/readdir", many, "count", 5000)
	run("ReadDir5000/fs.list", "/list", many, "count", 5000)
}

// FS.Read (raw replies) returns the same bytes as the mount.
func TestWasmFSReadMatchesMount(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	root := t.TempDir()
	path := filepath.Join(root, "data.bin")
	data := make([]byte, 3<<20+123)
	for i := range data {
		data[i] = byte(i * 31 >> 3)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sb, _ := newFilesSandbox(t, fsGuestModule(t), root)
	got := guestGet(t, sb, "/readchunks", map[string]string{"p": path})
	if got["size"] != float64(len(data)) || got["crc"] != float64(crc32.ChecksumIEEE(data)) {
		t.Fatal(got)
	}
}
