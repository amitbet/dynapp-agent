package hosted

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/tetratelabs/wazero"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	wazerosys "github.com/tetratelabs/wazero/sys"
)

// Read-only WASI mounts of the owner's folders (server.files with the Wasm
// runtime, capability fs.wasi). Each existing root is preopened at its
// guest path, so os.Open, os.ReadDir and filepath.WalkDir work on it
// directly. Every access goes through os.Root at the root's real path: no
// `..` or symlink leaves it, and every write fails with EROFS.

// CapFSWasi and CapFSWatch are the server.requires tokens for parts C and
// D of docs/design-wasm-service-runtime.md.
const (
	CapFSWasi  = "fs.wasi"
	CapFSWatch = "fs.watch"
)

// guestMountPath is where a host folder appears in the guest: the host
// path in slash form. On Windows the drive becomes a lower-case top-level
// folder (C:\Photos → /c/Photos) and a UNC share lives under /unc
// (\\nas\media\tv → /unc/nas/media/tv). goos is a parameter so the
// mapping is testable on every OS.
func guestMountPath(hostPath, goos string) string {
	if goos != "windows" {
		return path.Clean(hostPath)
	}
	slashed := strings.ReplaceAll(hostPath, `\`, "/")
	switch {
	case strings.HasPrefix(slashed, "//"):
		return path.Clean("/unc/" + strings.TrimLeft(slashed, "/"))
	case len(slashed) >= 2 && isLetter(slashed[0]) && slashed[1] == ':':
		return path.Clean("/" + strings.ToLower(slashed[:1]) + "/" + slashed[2:])
	}
	return path.Clean("/" + slashed)
}

// wasiMount is one root as mounted in the guest.
type wasiMount struct {
	guest string
	root  fileRoot
}

// rootMounts lists the mounts for the current roots (none without
// server.files or for the JavaScript runtime). Two roots with the same
// guest path mount once.
func (h *hostAPI) rootMounts() []wasiMount {
	if h == nil || h.spec == nil || !h.spec.Has(PermFiles) || h.spec.Runtime != RuntimeWasm {
		return nil
	}
	var mounts []wasiMount
	seen := map[string]bool{}
	for _, root := range h.fileRoots() {
		guest := guestMountPath(root.Path, runtime.GOOS)
		if seen[guest] {
			continue
		}
		seen[guest] = true
		mounts = append(mounts, wasiMount{guest: guest, root: root})
	}
	return mounts
}

// wasiFSConfig adds a read-only mount for every existing server.files
// root to base. The Wasm sandbox applies it whenever it instantiates a
// module; a change to the owner's folder list restarts the server, so the
// mounts follow it.
func (h *hostAPI) wasiFSConfig(base wazero.FSConfig) wazero.FSConfig {
	if base == nil {
		base = wazero.NewFSConfig()
	}
	for _, mount := range h.rootMounts() {
		base = base.(sysfs.FSConfig).WithSysFSMount(&rootFS{root: mount.root}, mount.guest)
	}
	return base
}

// rootFS is an experimental/sys.FS over one owner folder. It opens an
// os.Root per operation (like fs.*), so a renamed or replaced root is
// never followed to a stale location and no descriptor outlives the call.
type rootFS struct {
	experimentalsys.UnimplementedFS
	root fileRoot
	// write enables the write surface (wasi_write.go): server.disk, or
	// server.files with "write": true.
	write bool
	// quota limits server.disk; nil means no quota.
	quota *diskQuota
}

// String names the mount in wazero's diagnostics.
func (r *rootFS) String() string { return r.root.Path }

// rel turns a guest path (relative to the mount, slash separated) into a
// path for os.Root, applying the same namespace rules as fs.*.
func (r *rootFS) rel(name string) (string, experimentalsys.Errno) {
	if strings.ContainsRune(name, 0) {
		return "", experimentalsys.EINVAL
	}
	clean := strings.TrimLeft(path.Clean(name), "/")
	if clean == "" {
		clean = "."
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		// Never clamp: `..` past the mount is an escape attempt.
		return "", experimentalsys.EACCES
	}
	if runtime.GOOS == "windows" {
		// A backslash or colon in a guest name would change meaning on the
		// host (separator, drive or alternate data stream).
		if strings.ContainsAny(clean, `\:`) {
			return "", experimentalsys.ENOENT
		}
		hostPath := filepath.Join(r.root.Path, filepath.FromSlash(clean))
		if validateNamespace(hostPath, []string{r.root.Path}, runtime.GOOS) != nil {
			return "", experimentalsys.EACCES
		}
	}
	return filepath.FromSlash(clean), 0
}

func (r *rootFS) open() (*os.Root, experimentalsys.Errno) {
	root, err := os.OpenRoot(r.root.real)
	if err != nil {
		return nil, wasiErrno(err)
	}
	return root, 0
}

// wasiErrno maps an os.Root error. An escape (`..` or a symlink leaving
// the root) is EACCES.
func wasiErrno(err error) experimentalsys.Errno {
	if err == nil {
		return 0
	}
	if strings.Contains(err.Error(), "escapes") {
		return experimentalsys.EACCES
	}
	// Match os.Root's not-exist semantics before wazero translates Windows
	// ERROR_PATH_NOT_FOUND into ENOTDIR.
	if errors.Is(err, fs.ErrNotExist) {
		return experimentalsys.ENOENT
	}
	if errno := experimentalsys.UnwrapOSError(err); errno != 0 {
		return errno
	}
	return experimentalsys.EIO
}

const wasiWriteFlags = experimentalsys.O_WRONLY | experimentalsys.O_RDWR | experimentalsys.O_APPEND |
	experimentalsys.O_CREAT | experimentalsys.O_TRUNC

// OpenFile opens a file or folder. On a read-only mount any flag that
// could write fails with EROFS.
func (r *rootFS) OpenFile(name string, flag experimentalsys.Oflag, perm fs.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	if flag&wasiWriteFlags != 0 && r.write {
		return r.openWrite(name, flag, perm)
	}
	if flag&wasiWriteFlags != 0 {
		if flag&experimentalsys.O_DIRECTORY != 0 && flag&(experimentalsys.O_WRONLY|experimentalsys.O_RDWR) != 0 {
			return nil, experimentalsys.EISDIR
		}
		return nil, experimentalsys.EROFS
	}
	rel, errno := r.rel(name)
	if errno != 0 {
		return nil, errno
	}
	root, errno := r.open()
	if errno != 0 {
		return nil, errno
	}
	defer root.Close()
	if flag&experimentalsys.O_NOFOLLOW != 0 {
		if info, err := root.Lstat(rel); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return nil, experimentalsys.ELOOP
		}
	}
	var opened *rootFile[int64]
	// On a mount with a quota the open is tracked (wasi_write.go): under
	// the quota's lock, so a concurrent unlink cannot slip between the
	// open and its tracking.
	errno = r.locked(func() experimentalsys.Errno {
		file, err := root.OpenFile(rel, os.O_RDONLY|openNonblock, 0)
		if err != nil {
			return wasiErrno(err)
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			return wasiErrno(err)
		}
		if flag&experimentalsys.O_DIRECTORY != 0 && !info.IsDir() {
			file.Close()
			return experimentalsys.ENOTDIR
		}
		// Only regular files and folders: a FIFO or device could block a
		// host read where the call watchdog cannot interrupt it.
		if !info.IsDir() && !info.Mode().IsRegular() {
			file.Close()
			return experimentalsys.EACCES
		}
		opened = &rootFile[int64]{fs: r, rel: rel, file: file, dir: info.IsDir(), st: wazerosys.NewStat_t(info)}
		if r.quota != nil && !info.IsDir() {
			opened.entry = r.quota.trackOpenLocked(info)
		}
		return 0
	})
	if errno != 0 {
		return nil, errno
	}
	return opened, 0
}

// Stat follows symlinks that stay inside the root.
func (r *rootFS) Stat(name string) (wazerosys.Stat_t, experimentalsys.Errno) {
	return r.stat(name, false)
}

// Lstat describes a symlink itself, even one that points outside.
func (r *rootFS) Lstat(name string) (wazerosys.Stat_t, experimentalsys.Errno) {
	return r.stat(name, true)
}

func (r *rootFS) stat(name string, link bool) (wazerosys.Stat_t, experimentalsys.Errno) {
	rel, errno := r.rel(name)
	if errno != 0 {
		return wazerosys.Stat_t{}, errno
	}
	root, errno := r.open()
	if errno != 0 {
		return wazerosys.Stat_t{}, errno
	}
	defer root.Close()
	var info fs.FileInfo
	var err error
	if link {
		info, err = root.Lstat(rel)
	} else {
		info, err = root.Stat(rel)
	}
	if err != nil {
		return wazerosys.Stat_t{}, wasiErrno(err)
	}
	return wazerosys.NewStat_t(info), 0
}

// Readlink returns a link's target text (reading it does not follow it).
func (r *rootFS) Readlink(name string) (string, experimentalsys.Errno) {
	rel, errno := r.rel(name)
	if errno != 0 {
		return "", errno
	}
	root, errno := r.open()
	if errno != 0 {
		return "", errno
	}
	defer root.Close()
	target, err := root.Readlink(rel)
	if err != nil {
		return "", wasiErrno(err)
	}
	return filepath.ToSlash(target), 0
}

// Links are never created through WASI: a symlink could point the owner's
// other tools outside the folder, and a hard link would let one file count
// once against a quota but exist twice. The fs.link host op (mount_ops.go)
// makes hard links between the owner's writable folders.
func (r *rootFS) Link(string, string) experimentalsys.Errno {
	return r.readOnly(experimentalsys.ENOTSUP)
}
func (r *rootFS) Symlink(string, string) experimentalsys.Errno {
	return r.readOnly(experimentalsys.ENOTSUP)
}

// readOnly is EROFS on a read-only mount, else errno.
func (r *rootFS) readOnly(errno experimentalsys.Errno) experimentalsys.Errno {
	if !r.write {
		return experimentalsys.EROFS
	}
	return errno
}

// rootFile is an open file or folder under a rootFS. The type parameter
// is always int64: it only keeps go vet's stdmethods check from mistaking
// sys.File's Seek (which returns an Errno) for io.Seeker.
type rootFile[O ~int64] struct {
	experimentalsys.UnimplementedFile
	fs   *rootFS
	rel  string
	file *os.File
	dir  bool
	// writable: opened for writing (wasi_write.go); append: O_APPEND.
	writable, append bool
	st               wazerosys.Stat_t
	closed           bool
	// rewind reopens a folder before the next Readdir (Seek to 0).
	rewind bool
	// entry tracks the open file on a mount with a quota (wasi_write.go).
	entry *openEntry
}

func (f *rootFile[O]) Dev() (uint64, experimentalsys.Errno)          { return f.st.Dev, 0 }
func (f *rootFile[O]) Ino() (wazerosys.Inode, experimentalsys.Errno) { return f.st.Ino, 0 }
func (f *rootFile[O]) IsDir() (bool, experimentalsys.Errno)          { return f.dir, 0 }
func (f *rootFile[O]) IsAppend() bool                                { return f.append }

func (f *rootFile[O]) Stat() (wazerosys.Stat_t, experimentalsys.Errno) {
	if f.closed {
		return wazerosys.Stat_t{}, experimentalsys.EBADF
	}
	info, err := f.file.Stat()
	if err != nil {
		return wazerosys.Stat_t{}, wasiErrno(err)
	}
	st := wazerosys.NewStat_t(info)
	// The identity of an open file never changes.
	st.Dev, st.Ino = f.st.Dev, f.st.Ino
	return st, 0
}

func (f *rootFile[O]) Read(buf []byte) (int, experimentalsys.Errno) {
	if errno := f.checkFile(); errno != 0 {
		return 0, errno
	}
	if len(buf) == 0 {
		return 0, 0
	}
	n, err := f.file.Read(buf)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return n, wasiErrno(err)
}

func (f *rootFile[O]) Pread(buf []byte, offset int64) (int, experimentalsys.Errno) {
	if errno := f.checkFile(); errno != 0 {
		return 0, errno
	}
	if offset < 0 {
		return 0, experimentalsys.EINVAL
	}
	if len(buf) == 0 {
		return 0, 0
	}
	n, err := f.file.ReadAt(buf, offset)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return n, wasiErrno(err)
}

func (f *rootFile[O]) Seek(offset O, whence int) (O, experimentalsys.Errno) {
	if f.closed {
		return 0, experimentalsys.EBADF
	}
	if whence < io.SeekStart || whence > io.SeekEnd {
		return 0, experimentalsys.EINVAL
	}
	if f.dir {
		// Folders only rewind (wazero's dirent cache seeks to 0).
		if offset != 0 || whence != io.SeekStart {
			return 0, experimentalsys.EISDIR
		}
		f.rewind = true
		return 0, 0
	}
	position, err := f.file.Seek(int64(offset), whence)
	return O(position), wasiErrno(err)
}

// Readdir returns up to n entries (all when n <= 0) with their types from
// the directory read itself: a symlink is reported as a symlink, never
// followed. Inodes are 0 (wasi-libc and Go's os package accept that).
func (f *rootFile[O]) Readdir(n int) ([]experimentalsys.Dirent, experimentalsys.Errno) {
	if f.closed {
		return nil, experimentalsys.EBADF
	}
	if !f.dir {
		return nil, experimentalsys.ENOTDIR
	}
	if f.rewind {
		f.rewind = false
		root, errno := f.fs.open()
		if errno != 0 {
			return nil, errno
		}
		reopened, err := root.OpenFile(f.rel, os.O_RDONLY, 0)
		root.Close()
		if err != nil {
			return nil, wasiErrno(err)
		}
		_ = f.file.Close()
		f.file = reopened
	}
	entries, err := f.file.ReadDir(n)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, wasiErrno(err)
	}
	dirents := make([]experimentalsys.Dirent, 0, len(entries))
	for _, entry := range entries {
		dirents = append(dirents, experimentalsys.Dirent{Name: entry.Name(), Type: entry.Type()})
	}
	return dirents, 0
}

func (f *rootFile[O]) writeErrno() experimentalsys.Errno {
	if f.closed {
		return experimentalsys.EBADF
	}
	if f.dir {
		return experimentalsys.EISDIR
	}
	if !f.writable {
		return experimentalsys.EBADF
	}
	return 0
}

func (f *rootFile[O]) checkFile() experimentalsys.Errno {
	if f.closed {
		return experimentalsys.EBADF
	}
	if f.dir {
		return experimentalsys.EISDIR
	}
	return 0
}

func (f *rootFile[O]) Close() experimentalsys.Errno {
	if f.closed {
		return 0
	}
	f.closed = true
	if f.entry != nil {
		q := f.fs.quota
		q.mu.Lock()
		defer q.mu.Unlock()
		q.closeOpenLocked(f.entry, f.file)
	}
	return experimentalsys.UnwrapOSError(f.file.Close())
}

// fsCapabilities lists the RuntimeInfo tokens for WASI mounts and, where
// this platform has a native watcher, file watching.
func fsCapabilities() []string {
	names := []string{CapFSWasi, CapFSWrite, CapDiskV1, CapFSLinks, CapFSSpace}
	if watchSupported {
		names = append(names, CapFSWatch)
	}
	return names
}
