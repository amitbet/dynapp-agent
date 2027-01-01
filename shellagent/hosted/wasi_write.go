package hosted

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

// Writable WASI mounts (capabilities fs.write and disk.v1):
//
//   - server.disk: a private folder, data/disk, mounted read-write at
//     /data with a quota (quotaMB, default 1024).
//   - server.files with "write": true: the owner's folders are mounted
//     read-write, without a quota.
//
// Both use rootFS (wasi_mounts.go) with write set, so every path still
// goes through os.Root (no escape through `..` or symlinks, including a
// rename's destination) and the Windows namespace refusals. Links are
// never created. The fs.* host ops stay read-only.
//
// Quota accounting: usage is the sum of the regular files' sizes plus
// diskEntryBytes for every file and folder. It is computed once per
// server start by walking the folder and then updated by every operation
// that changes it. Those operations run under the quota's mutex, which is
// shared by every runtime of the server (the request runtime, parallel
// read workers, isolated jobs and the service runtime), and measure the
// file size before and after, so concurrent writers cannot overshoot. A
// write or extension past the quota fails with ENOSPC (see
// wasi_nospace.go for how ENOSPC reaches the guest).

const (
	CapFSWrite = "fs.write"
	CapDiskV1  = "disk.v1"

	diskGuestPath = "/data"
	// diskEntryBytes is charged for every file and folder, so empty files
	// cannot exhaust the owner's disk.
	diskEntryBytes = 512
)

// DiskQuotaBytes is the server.disk quota (0 without the permission).
func (s *Spec) DiskQuotaBytes() int64 {
	p := s.permission(PermDisk)
	if p == nil {
		return 0
	}
	quota := p.QuotaMB
	if quota == 0 {
		quota = defaultBlobQuotaMB
	}
	return int64(quota) << 20
}

// FilesWrite reports whether server.files mounts the roots read-write.
func (s *Spec) FilesWrite() bool {
	p := s.permission(PermFiles)
	return p != nil && p.Write
}

type diskQuota struct {
	mu    sync.Mutex
	used  int64
	limit int64
	// reserved is set aside for writers outside the guest's file system
	// (media.convert's ffmpeg): ordinary writes see limit - reserved.
	reserved int64
	// open tracks the files open in the guest by identity, so a file
	// removed or replaced while open stays charged until its last close
	// (its blocks are only freed then). Under mu.
	open map[openFileKey][]*openEntry
}

// openFileKey buckets open files by device and inode. Where the platform
// reports neither (Windows), every file shares one bucket and os.SameFile
// tells them apart.
type openFileKey struct{ dev, ino uint64 }

// openEntry is one open file and the number of guest descriptors on it.
// orphaned means its last name was removed or replaced: it is still
// charged, and the final close refunds it.
type openEntry struct {
	key      openFileKey
	info     fs.FileInfo
	count    int
	orphaned bool
}

func openKeyOf(info fs.FileInfo) openFileKey {
	st := statOf(info)
	return openFileKey{dev: st.Dev, ino: st.Ino}
}

// findOpenLocked returns the entry of the named (not orphaned) file info
// describes, or nil.
func (q *diskQuota) findOpenLocked(info fs.FileInfo) *openEntry {
	if len(q.open) == 0 {
		return nil
	}
	for _, entry := range q.open[openKeyOf(info)] {
		if !entry.orphaned && os.SameFile(entry.info, info) {
			return entry
		}
	}
	return nil
}

// trackOpenLocked counts one more descriptor on the file info describes
// (from the open descriptor's Stat).
func (q *diskQuota) trackOpenLocked(info fs.FileInfo) *openEntry {
	if entry := q.findOpenLocked(info); entry != nil {
		entry.count++
		return entry
	}
	if q.open == nil {
		q.open = map[openFileKey][]*openEntry{}
	}
	entry := &openEntry{key: openKeyOf(info), info: info, count: 1}
	q.open[entry.key] = append(q.open[entry.key], entry)
	return entry
}

// closeOpenLocked drops one descriptor of entry; file is that descriptor,
// still open. The last close of an orphaned file refunds it.
func (q *diskQuota) closeOpenLocked(entry *openEntry, file *os.File) {
	entry.count--
	if entry.count > 0 {
		return
	}
	bucket := q.open[entry.key]
	for i, other := range bucket {
		if other == entry {
			bucket = append(bucket[:i], bucket[i+1:]...)
			break
		}
	}
	if len(bucket) == 0 {
		delete(q.open, entry.key)
	} else {
		q.open[entry.key] = bucket
	}
	if entry.orphaned {
		size := int64(diskEntryBytes)
		if info, err := file.Stat(); err == nil {
			size = entrySize(info)
		}
		q.used = max(0, q.used-size)
	}
}

// removalLocked prepares the removal or replacement of the entry info
// describes (call it before the removal). freed is what the removal frees
// now: the entry's size, or nothing while the guest still has the file
// open, as its blocks stay in use until its last close, which then
// refunds it. Call commit once the removal succeeded.
func (q *diskQuota) removalLocked(info fs.FileInfo) (freed int64, commit func()) {
	var entry *openEntry
	if q != nil && info.Mode().IsRegular() {
		entry = q.findOpenLocked(info)
	}
	if entry == nil {
		return entrySize(info), func() {}
	}
	return 0, func() { entry.orphaned = true }
}

// usage returns the bytes in use and the quota.
func (q *diskQuota) usage() (int64, int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.used, q.limit
}

// reserve sets aside up to want bytes of the free space (not already
// reserved) and returns how many it set aside, 0 when nothing is free.
// Give them back with unreserve (or unreserveLocked) on every path.
func (q *diskQuota) reserve(want int64) int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := min(want, q.limit-q.used-q.reserved)
	if n <= 0 {
		return 0
	}
	q.reserved += n
	return n
}

func (q *diskQuota) unreserve(n int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.unreserveLocked(n)
}

func (q *diskQuota) unreserveLocked(n int64) { q.reserved = max(0, q.reserved-n) }

// diskState lives on the top-level hostAPI: one usage count per server
// start, shared by all of its runtimes.
type diskState struct {
	once  sync.Once
	quota *diskQuota
	root  fileRoot
	err   error
}

// diskFolderName is server.disk's folder inside the server's data folder.
// diskStagingName is a sibling the guest cannot see, on the same file
// system, where host writers (media.convert) build files before moving
// them into the disk folder. Neither is part of snapshots; the staging
// folder only ever holds unfinished files and is emptied at every start.
const (
	diskFolderName  = "disk"
	diskStagingName = "disk-staging"
)

func (h *hostAPI) diskDir() string { return filepath.Join(h.dataDir, diskFolderName) }

func (h *hostAPI) diskStagingDir() string { return filepath.Join(h.dataDir, diskStagingName) }

// keepDisk moves fromData/disk to toData/disk when only the former
// exists. Snapshots leave server.disk out: it holds caches and working
// files up to 64 GB that would bloat every snapshot, and data the server
// must keep belongs in the database or blobs. A restore swaps the whole
// data folder, so the swap carries the disk folder over (and back on
// rollback or recovery of an interrupted restore).
func keepDisk(fromData, toData string) error {
	from, to := filepath.Join(fromData, diskFolderName), filepath.Join(toData, diskFolderName)
	if _, err := os.Lstat(from); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := os.Lstat(to); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(from, to)
}

// diskFolder creates data/disk and measures it (once per server start).
func (h *hostAPI) diskFolder() (fileRoot, *diskQuota, error) {
	if h.parent != nil {
		return h.parent.diskFolder()
	}
	h.disk.once.Do(func() {
		dir := h.diskDir()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			h.disk.err = err
			return
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			h.disk.err = errors.New("data/disk is not a folder")
			return
		}
		used, err := diskUsage(dir)
		if err != nil {
			h.disk.err = err
			return
		}
		// Leftovers of conversions interrupted by a crash or restart.
		if err := os.RemoveAll(h.diskStagingDir()); err != nil && h.log != nil {
			h.log.Add("warn", "could not empty "+diskStagingName+": "+err.Error())
		}
		h.disk.root = fileRoot{Path: dir, Name: "data", real: dir}
		h.disk.quota = &diskQuota{used: used, limit: h.spec.DiskQuotaBytes()}
	})
	return h.disk.root, h.disk.quota, h.disk.err
}

// diskUsage walks dir: regular file sizes plus diskEntryBytes per entry.
func diskUsage(dir string) (int64, error) {
	var used int64
	err := filepath.WalkDir(dir, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		used += diskEntryBytes
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			used += info.Size()
		}
		return nil
	})
	return used, err
}

// guestMount is one folder as the guest sees it.
type guestMount struct {
	guest string
	fs    *rootFS
}

// guestMounts lists the folders mounted in this server's Wasm guests:
// /data (server.disk) and the server.files roots (read-write with
// "write": true). A root whose guest path is /data itself yields to the
// private folder (fs.* still reaches it).
func (h *hostAPI) guestMounts() []guestMount {
	if h == nil || h.spec == nil || h.spec.Runtime != RuntimeWasm {
		return nil
	}
	var mounts []guestMount
	disk := h.spec.Has(PermDisk)
	if disk {
		root, quota, err := h.diskFolder()
		if err != nil {
			if h.log != nil {
				h.log.Add("warn", "server.disk unavailable: "+err.Error())
			}
		} else {
			mounts = append(mounts, guestMount{guest: diskGuestPath, fs: &rootFS{root: root, write: true, quota: quota}})
		}
	}
	write := h.spec.FilesWrite()
	for _, mount := range h.rootMounts() {
		if disk && mount.guest == diskGuestPath {
			if h.log != nil {
				h.log.Add("warn", "the folder "+mount.root.Path+" is not mounted: /data is the server's private folder")
			}
			continue
		}
		mounts = append(mounts, guestMount{guest: mount.guest, fs: &rootFS{root: mount.root, write: write}})
	}
	return mounts
}

// diskUsageOp is the disk.usage host op: {usedBytes, quotaBytes}.
func (h *hostAPI) diskUsageOp() (any, error) {
	if !h.spec.Has(PermDisk) {
		return nil, denied(PermDisk)
	}
	_, quota, err := h.diskFolder()
	if err != nil {
		return nil, &hostError{Code: "StorageError", Message: err.Error()}
	}
	used, limit := quota.usage()
	return map[string]int64{"usedBytes": used, "quotaBytes": limit}, nil
}

var errOutsideMounts = &hostError{Code: "PermissionDenied", Message: "the path is outside the server's mounted folders"}

// guestPathMount finds the mount a guest path (/data/... or a root's guest
// path) falls under and the path's confined spelling inside it.
func (h *hostAPI) guestPathMount(guestPath string) (*guestMount, string, error) {
	if guestPath == "" || strings.ContainsRune(guestPath, 0) || !strings.HasPrefix(guestPath, "/") {
		return nil, "", invalid("the path must be an absolute guest path")
	}
	clean := path.Clean(guestPath)
	var best *guestMount
	mounts := h.guestMounts()
	for i := range mounts {
		mount := &mounts[i]
		if (clean == mount.guest || mount.guest == "/" || strings.HasPrefix(clean, mount.guest+"/")) &&
			(best == nil || len(mount.guest) > len(best.guest)) {
			best = mount
		}
	}
	if best == nil {
		return nil, "", errOutsideMounts
	}
	rel, errno := best.fs.rel(strings.TrimPrefix(clean, best.guest))
	if errno != 0 {
		return nil, "", errOutsideMounts
	}
	return best, rel, nil
}

// openGuestFile maps a guest path under a mount to the host file through
// the mount's confinement and opens it for streaming. Only regular files.
func (h *hostAPI) openGuestFile(guestPath string) (*os.File, fs.FileInfo, error) {
	best, rel, err := h.guestPathMount(guestPath)
	if err != nil {
		return nil, nil, err
	}
	root, errno := best.fs.open()
	if errno != 0 {
		return nil, nil, &hostError{Code: "NotFound", Message: "the folder is not available"}
	}
	defer root.Close()
	file, err := root.OpenFile(rel, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, nil, rootError(err)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, invalid("%s is not a regular file", path.Clean(guestPath))
	}
	return file, info, nil
}

// ---- rootFS write surface ----

// locked runs fn under the quota's mutex (directly without a quota).
func (r *rootFS) locked(fn func() experimentalsys.Errno) experimentalsys.Errno {
	if r.quota == nil {
		return fn()
	}
	r.quota.mu.Lock()
	defer r.quota.mu.Unlock()
	return fn()
}

// charge adds delta to the usage; the caller holds the lock.
func (r *rootFS) chargeLocked(delta int64) {
	if r.quota != nil {
		r.quota.used = max(0, r.quota.used+delta)
	}
}

// fitsLocked reports whether growth more bytes fit; the caller holds the
// lock.
func (r *rootFS) fitsLocked(growth int64) bool {
	return r.quota == nil || growth <= 0 || r.quota.used+r.quota.reserved+growth <= r.quota.limit
}

func (r *rootFS) filePerm(perm fs.FileMode) fs.FileMode {
	if r.quota != nil {
		return 0o600 // the private folder
	}
	return perm&0o777 | 0o600
}

func (r *rootFS) dirPerm(perm fs.FileMode) fs.FileMode {
	if r.quota != nil {
		return 0o700
	}
	return perm&0o777 | 0o700
}

// entrySize is what an existing entry counts against the quota.
func entrySize(info fs.FileInfo) int64 {
	if info.Mode().IsRegular() {
		return info.Size() + diskEntryBytes
	}
	return diskEntryBytes
}

func (r *rootFS) openWrite(name string, flag experimentalsys.Oflag, perm fs.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	if flag&experimentalsys.O_DIRECTORY != 0 {
		return nil, experimentalsys.EISDIR
	}
	rel, errno := r.rel(name)
	if errno != 0 {
		return nil, errno
	}
	if rel == "." {
		return nil, experimentalsys.EISDIR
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
	osFlag := os.O_RDONLY
	switch {
	case flag&experimentalsys.O_RDWR != 0:
		osFlag = os.O_RDWR
	case flag&experimentalsys.O_WRONLY != 0:
		osFlag = os.O_WRONLY
	}
	for _, pair := range [][2]int{{int(experimentalsys.O_CREAT), os.O_CREATE}, {int(experimentalsys.O_EXCL), os.O_EXCL},
		{int(experimentalsys.O_TRUNC), os.O_TRUNC}, {int(experimentalsys.O_APPEND), os.O_APPEND}} {
		if int(flag)&pair[0] != 0 {
			osFlag |= pair[1]
		}
	}
	var opened *rootFile[int64]
	errno = r.locked(func() experimentalsys.Errno {
		before, statErr := root.Stat(rel)
		existed := statErr == nil
		if existed && before.IsDir() {
			return experimentalsys.EISDIR
		}
		if !existed && osFlag&os.O_CREATE != 0 && !r.fitsLocked(diskEntryBytes) {
			return noSpace()
		}
		file, err := root.OpenFile(rel, osFlag|openNonblock, r.filePerm(perm))
		if err != nil {
			return wasiErrno(err)
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			return wasiErrno(err)
		}
		if !info.Mode().IsRegular() {
			file.Close()
			return experimentalsys.EACCES
		}
		if existed {
			r.chargeLocked(info.Size() - before.Size())
		} else {
			r.chargeLocked(entrySize(info))
		}
		opened = &rootFile[int64]{fs: r, rel: rel, file: file, st: statOf(info), writable: osFlag&(os.O_WRONLY|os.O_RDWR) != 0,
			append: osFlag&os.O_APPEND != 0}
		if r.quota != nil {
			opened.entry = r.quota.trackOpenLocked(info)
		}
		return 0
	})
	if errno != 0 {
		return nil, errno
	}
	return opened, 0
}

func (r *rootFS) Mkdir(name string, perm fs.FileMode) experimentalsys.Errno {
	if !r.write {
		return experimentalsys.EROFS
	}
	return r.pathOp(name, func(root *os.Root, rel string) experimentalsys.Errno {
		if rel == "." {
			return experimentalsys.EEXIST
		}
		if !r.fitsLocked(diskEntryBytes) {
			return noSpace()
		}
		if err := root.Mkdir(rel, r.dirPerm(perm)); err != nil {
			return wasiErrno(err)
		}
		r.chargeLocked(diskEntryBytes)
		return 0
	})
}

func (r *rootFS) Rmdir(name string) experimentalsys.Errno {
	if !r.write {
		return experimentalsys.EROFS
	}
	return r.pathOp(name, func(root *os.Root, rel string) experimentalsys.Errno {
		info, err := root.Lstat(rel)
		switch {
		case rel == ".":
			return experimentalsys.EACCES
		case err != nil:
			return wasiErrno(err)
		case !info.IsDir():
			return experimentalsys.ENOTDIR
		}
		if err := root.Remove(rel); err != nil {
			return wasiErrno(err)
		}
		r.chargeLocked(-diskEntryBytes)
		return 0
	})
}

func (r *rootFS) Unlink(name string) experimentalsys.Errno {
	if !r.write {
		return experimentalsys.EROFS
	}
	return r.pathOp(name, func(root *os.Root, rel string) experimentalsys.Errno {
		info, err := root.Lstat(rel)
		switch {
		case err != nil:
			return wasiErrno(err)
		case info.IsDir():
			return experimentalsys.EISDIR
		}
		freed, commit := r.quota.removalLocked(info)
		if err := root.Remove(rel); err != nil {
			return wasiErrno(err)
		}
		commit()
		r.chargeLocked(-freed)
		return 0
	})
}

// Rename moves within the mount; os.Root confines both ends. Replacing an
// existing destination frees its space (at its last close if the guest
// has it open). A rename onto the same file (the
// same path, or a case-only alias on a case-insensitive file system)
// replaces nothing and frees nothing.
func (r *rootFS) Rename(from, to string) experimentalsys.Errno {
	if !r.write {
		return experimentalsys.EROFS
	}
	toRel, errno := r.rel(to)
	if errno != 0 {
		return errno
	}
	return r.pathOp(from, func(root *os.Root, fromRel string) experimentalsys.Errno {
		if fromRel == "." || toRel == "." {
			return experimentalsys.EACCES
		}
		var freed int64
		commit := func() {}
		if info, err := root.Lstat(toRel); err == nil {
			fromInfo, err := root.Lstat(fromRel)
			if err != nil {
				return wasiErrno(err)
			}
			if !os.SameFile(fromInfo, info) {
				freed, commit = r.quota.removalLocked(info)
			}
		}
		if err := root.Rename(fromRel, toRel); err != nil {
			return wasiErrno(err)
		}
		commit()
		r.chargeLocked(-freed)
		return 0
	})
}

// Chmod is accepted and ignored on writable mounts: the agent keeps its
// own permissions (owner read-write).
func (r *rootFS) Chmod(name string, _ fs.FileMode) experimentalsys.Errno {
	if !r.write {
		return experimentalsys.EROFS
	}
	_, errno := r.Stat(name)
	return errno
}

func (r *rootFS) Utimens(name string, atim, mtim int64) experimentalsys.Errno {
	if !r.write {
		return experimentalsys.EROFS
	}
	return r.pathOp(name, func(root *os.Root, rel string) experimentalsys.Errno {
		return setTimes(root, rel, atim, mtim)
	})
}

// pathOp resolves name, opens the root and runs fn under the quota lock.
func (r *rootFS) pathOp(name string, fn func(root *os.Root, rel string) experimentalsys.Errno) experimentalsys.Errno {
	rel, errno := r.rel(name)
	if errno != 0 {
		return errno
	}
	root, errno := r.open()
	if errno != 0 {
		return errno
	}
	defer root.Close()
	return r.locked(func() experimentalsys.Errno { return fn(root, rel) })
}

func setTimes(root *os.Root, rel string, atim, mtim int64) experimentalsys.Errno {
	if atim == experimentalsys.UTIME_OMIT || mtim == experimentalsys.UTIME_OMIT {
		info, err := root.Stat(rel)
		if err != nil {
			return wasiErrno(err)
		}
		st := statOf(info)
		if atim == experimentalsys.UTIME_OMIT {
			atim = st.Atim
		}
		if mtim == experimentalsys.UTIME_OMIT {
			mtim = st.Mtim
		}
	}
	return wasiErrno(root.Chtimes(rel, time.Unix(0, atim), time.Unix(0, mtim)))
}

// ---- rootFile write surface ----

// resize runs op, which may change the file's size to at most end(size),
// under the quota: past the quota it fails with ENOSPC before writing.
func (f *rootFile[O]) resize(end func(size int64) int64, op func() (int, error)) (int, experimentalsys.Errno) {
	if errno := f.writeErrno(); errno != 0 {
		return 0, errno
	}
	q := f.fs.quota
	if q == nil {
		n, err := op()
		return n, wasiErrno(err)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	info, err := f.file.Stat()
	if err != nil {
		return 0, wasiErrno(err)
	}
	size := info.Size()
	if !f.fs.fitsLocked(end(size) - size) {
		return 0, noSpace()
	}
	n, err := op()
	if after, statErr := f.file.Stat(); statErr == nil {
		f.fs.chargeLocked(after.Size() - size)
	}
	return n, wasiErrno(err)
}

func (f *rootFile[O]) Write(buf []byte) (int, experimentalsys.Errno) {
	if len(buf) == 0 {
		return 0, f.writeErrno()
	}
	return f.resize(func(size int64) int64 {
		if f.append {
			return size + int64(len(buf))
		}
		position, err := f.file.Seek(0, io.SeekCurrent)
		if err != nil {
			return size + int64(len(buf))
		}
		return max(size, position+int64(len(buf)))
	}, func() (int, error) { return f.file.Write(buf) })
}

func (f *rootFile[O]) Pwrite(buf []byte, offset int64) (int, experimentalsys.Errno) {
	if offset < 0 {
		return 0, experimentalsys.EINVAL
	}
	if f.append {
		// pwrite on an O_APPEND descriptor writes at the end on Linux and
		// is refused by Go's os package; wazero expects EINVAL-free
		// behaviour, so follow Linux.
		return f.Write(buf)
	}
	if len(buf) == 0 {
		return 0, f.writeErrno()
	}
	return f.resize(func(size int64) int64 { return max(size, offset+int64(len(buf))) },
		func() (int, error) { return f.file.WriteAt(buf, offset) })
}

func (f *rootFile[O]) Truncate(size int64) experimentalsys.Errno {
	if size < 0 {
		return experimentalsys.EINVAL
	}
	_, errno := f.resize(func(int64) int64 { return size }, func() (int, error) { return 0, f.file.Truncate(size) })
	return errno
}

func (f *rootFile[O]) Sync() experimentalsys.Errno {
	if f.closed {
		return experimentalsys.EBADF
	}
	if !f.writable {
		return 0
	}
	return wasiErrno(f.file.Sync())
}

func (f *rootFile[O]) Datasync() experimentalsys.Errno { return f.Sync() }

func (f *rootFile[O]) Utimens(atim, mtim int64) experimentalsys.Errno {
	if f.closed {
		return experimentalsys.EBADF
	}
	if !f.fs.write {
		return experimentalsys.EROFS
	}
	root, errno := f.fs.open()
	if errno != 0 {
		return errno
	}
	defer root.Close()
	return setTimes(root, f.rel, atim, mtim)
}
