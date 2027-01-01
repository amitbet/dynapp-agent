package hosted

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Host ops on guest paths that WASI cannot express, because WASI refuses
// operations between two mounts:
//
//   - fs.link {from, to}: a hard link to a regular file.
//   - fs.rename {from, to}: a move within one file system.
//   - fs.space {path}: free and total bytes of the file system (the quota
//     for /data).
//
// fs.link and fs.rename need server.files with "write": true and work only
// on the owner's folders: /data has a quota, which a second name for an
// outside file (or a file moved in) would bypass.

const (
	// CapFSLinks covers fs.link and fs.rename.
	CapFSLinks = "fs.links"
	CapFSSpace = "fs.space"
)

func (h *hostAPI) mountOp(op string, payload json.RawMessage) (any, error) {
	var args struct {
		From string `json:"from"`
		To   string `json:"to"`
		Path string `json:"path"`
	}
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	if op == "fs.space" {
		return h.mountSpace(args.Path)
	}
	if !h.spec.Has(PermFiles) {
		return nil, denied(PermFiles)
	}
	if !h.spec.FilesWrite() {
		return nil, &hostError{Code: "PermissionDenied", Message: `server.files needs "write": true`}
	}
	from, err := h.mountEntry(args.From)
	if err != nil {
		return nil, err
	}
	defer from.close()
	to, err := h.mountEntry(args.To)
	if err != nil {
		return nil, err
	}
	defer to.close()
	info, err := from.root.Lstat(from.rel)
	if err != nil {
		return nil, mountError(err)
	}
	if op == "fs.link" {
		if !info.Mode().IsRegular() {
			return nil, invalid("only a regular file can be linked")
		}
		return nil, mountError(linkEntry(from, to))
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, invalid("only a file or folder can be moved")
	}
	return nil, mountError(renameEntry(from, to))
}

// mountedEntry is one name in an owner folder: the folder holding it, opened
// through os.Root (so no symlink leads out), and its base name.
type mountedEntry struct {
	root   *os.Root
	parent *os.File
	rel    string
	base   string
}

func (e *mountedEntry) close() {
	_ = e.parent.Close()
	_ = e.root.Close()
}

func (h *hostAPI) mountEntry(guestPath string) (*mountedEntry, error) {
	mount, rel, err := h.guestPathMount(guestPath)
	if err != nil {
		return nil, err
	}
	if mount.fs.quota != nil {
		return nil, invalid("fs.link and fs.rename work on the owner's folders, not on %s", diskGuestPath)
	}
	if rel == "." {
		return nil, invalid("the path is a whole folder the owner shared")
	}
	root, errno := mount.fs.open()
	if errno != 0 {
		return nil, &hostError{Code: "NotFound", Message: "the folder is not available"}
	}
	parent, err := root.Open(filepath.Dir(rel))
	if err != nil {
		root.Close()
		return nil, mountError(err)
	}
	if info, err := parent.Stat(); err != nil || !info.IsDir() {
		parent.Close()
		root.Close()
		return nil, &hostError{Code: "NotFound", Message: "the parent folder does not exist"}
	}
	return &mountedEntry{root: root, parent: parent, rel: rel, base: filepath.Base(rel)}, nil
}

func (h *hostAPI) mountSpace(guestPath string) (any, error) {
	mount, rel, err := h.guestPathMount(guestPath)
	if err != nil {
		return nil, err
	}
	if q := mount.fs.quota; q != nil {
		used, limit := q.usage()
		return map[string]int64{"freeBytes": max(0, limit-used), "totalBytes": limit}, nil
	}
	root, errno := mount.fs.open()
	if errno != 0 {
		return nil, &hostError{Code: "NotFound", Message: "the folder is not available"}
	}
	defer root.Close()
	folder, err := root.Open(rel)
	if err != nil {
		return nil, mountError(err)
	}
	defer folder.Close()
	free, total, err := fileSystemSpace(folder)
	if err != nil {
		return nil, mountError(err)
	}
	return map[string]int64{"freeBytes": free, "totalBytes": total}, nil
}

// mountError names the failures a server acts on: it copies instead on
// CrossDevice and Unsupported.
func mountError(err error) error {
	if err == nil {
		return nil
	}
	code := ""
	switch {
	case crossDevice(err):
		code = "CrossDevice"
	case linkUnsupported(err):
		code = "Unsupported"
	case errors.Is(err, fs.ErrExist):
		code = "AlreadyExists"
	case errors.Is(err, syscall.ENOTEMPTY):
		code = "AlreadyExists"
	default:
		return rootError(err)
	}
	return &hostError{Code: code, Message: err.Error()}
}
