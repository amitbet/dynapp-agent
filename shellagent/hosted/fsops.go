package hosted

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Read-only access to owner-approved folders (server.files, section 4c).
// Every path is absolute, cleaned and resolved through symlinks; the result
// must stay under one of the roots the owner listed in the server's `paths`
// config entry.

const (
	maxListEntries = 10000
	maxFSRead      = 1 << 20
)

// FileEntry is fs.list / fs.stat's entry shape.
type FileEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	MtimeMs int64  `json:"mtimeMs"`
	CtimeMs int64  `json:"ctimeMs"`
}

type fileRoot struct {
	Path string `json:"path"`
	Name string `json:"name"`
	// GuestPath is where the Wasm runtime mounts the root (fs.wasi);
	// empty for the JavaScript runtime.
	GuestPath string `json:"guestPath,omitempty"`
	real      string
}

// fileRoots returns the owner's configured roots that exist, with their
// resolved real paths. The roots come only from the owner's stored value
// (packages cannot default it; see ConfigField.ownerOnly).
func (h *hostAPI) fileRoots() []fileRoot {
	key := h.spec.FilesConfigKey()
	if key == "" || h.config == nil {
		return nil
	}
	var configured []string
	switch value := h.config()[key].(type) {
	case []string:
		configured = value
	case []any:
		for _, item := range value {
			if text, ok := item.(string); ok {
				configured = append(configured, text)
			}
		}
	}
	roots := make([]fileRoot, 0, len(configured))
	for _, root := range configured {
		if !filepath.IsAbs(root) || validateNamespace(root, []string{root}, runtime.GOOS) != nil {
			continue
		}
		clean := filepath.Clean(root)
		real, err := filepath.EvalSymlinks(clean)
		if err != nil {
			continue
		}
		if info, err := os.Stat(real); err != nil || !info.IsDir() {
			continue
		}
		name := filepath.Base(clean)
		if name == string(filepath.Separator) || name == "." || name == "" {
			name = clean
		}
		root := fileRoot{Path: clean, Name: name, real: real}
		if h.spec.Runtime == RuntimeWasm {
			root.GuestPath = guestMountPath(clean, runtime.GOOS)
		}
		roots = append(roots, root)
	}
	return roots
}

// within reports whether target is root or below it.
func within(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

var errOutsideRoots = &hostError{Code: "PermissionDenied", Message: "the path is outside the server's folders"}

// confinedPath is a guest path resolved under one root.
type confinedPath struct {
	// clean is the guest's spelling, cleaned.
	clean string
	root  fileRoot
	// rel is the symlink-resolved path relative to root.real.
	rel string
}

// resolveFile confines p to the roots. The namespace and the lexical path
// are checked before anything touches the file system, so paths outside
// the roots are never even stat-ed. Symlinks are then resolved and the
// result must stay under a root's real path. Opens go through os.Root, so
// a component swapped for an escaping symlink after this check still
// cannot leave the root.
func (h *hostAPI) resolveFile(p string) (confinedPath, error) {
	if !h.spec.Has(PermFiles) {
		return confinedPath{}, denied(PermFiles)
	}
	if p == "" || strings.ContainsRune(p, 0) || !filepath.IsAbs(p) {
		return confinedPath{}, invalid("path must be an absolute path")
	}
	roots := h.fileRoots()
	rootPaths := make([]string, 0, len(roots))
	for _, root := range roots {
		rootPaths = append(rootPaths, root.Path)
	}
	if err := validateNamespace(p, rootPaths, runtime.GOOS); err != nil {
		return confinedPath{}, &hostError{Code: "PermissionDenied", Message: err.Error()}
	}
	clean := filepath.Clean(p)
	lexical := false
	for _, root := range roots {
		if within(root.Path, clean) || within(root.real, clean) {
			lexical = true
		}
	}
	if !lexical {
		return confinedPath{}, errOutsideRoots
	}
	real, err := filepath.EvalSymlinks(clean)
	if errors.Is(err, fs.ErrNotExist) {
		return confinedPath{clean: clean}, &notFoundError{path: clean}
	}
	if err != nil {
		return confinedPath{}, errOutsideRoots
	}
	for _, root := range roots {
		if within(root.real, real) {
			rel, err := filepath.Rel(root.real, real)
			if err != nil {
				break
			}
			return confinedPath{clean: clean, root: root, rel: rel}, nil
		}
	}
	return confinedPath{}, errOutsideRoots
}

// rootError maps an os.Root error: an escape is PermissionDenied.
func rootError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return &hostError{Code: "NotFound", Message: err.Error()}
	}
	if err != nil && strings.Contains(err.Error(), "escapes") {
		return errOutsideRoots
	}
	if err != nil {
		return &hostError{Code: "IOError", Message: err.Error()}
	}
	return nil
}

// open opens the path read-only through its root. O_NONBLOCK keeps a FIFO
// from blocking the open; callers that read require a regular file.
func (c confinedPath) open() (*os.File, error) {
	root, err := os.OpenRoot(c.root.real)
	if err != nil {
		return nil, rootError(err)
	}
	defer root.Close()
	file, err := root.OpenFile(c.rel, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, rootError(err)
	}
	return file, nil
}

// stat stats the path through its root (following in-root symlinks).
func (c confinedPath) stat(name string) (fs.FileInfo, error) {
	root, err := os.OpenRoot(c.root.real)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	target := c.rel
	if name != "" {
		target = filepath.Join(c.rel, name)
	}
	info, err := root.Stat(target)
	if err != nil && name != "" {
		// A link that leaves the root is listed, never opened.
		return root.Lstat(target)
	}
	return info, err
}

type notFoundError struct{ path string }

func (e *notFoundError) Error() string { return "no such file: " + e.path }
func (e *notFoundError) Unwrap() error { return fs.ErrNotExist }

func notFoundHostError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return &hostError{Code: "NotFound", Message: err.Error()}
	}
	return err
}

func fileEntry(name, guestPath string, info fs.FileInfo) FileEntry {
	entry := FileEntry{Name: name, Path: guestPath, IsDir: info.IsDir(), MtimeMs: info.ModTime().UnixMilli(), CtimeMs: createdMs(info)}
	if !entry.IsDir {
		entry.Size = info.Size()
	}
	return entry
}

func (h *hostAPI) fsOp(op string, payload json.RawMessage) (any, error) {
	if !h.spec.Has(PermFiles) {
		return nil, denied(PermFiles)
	}
	var args struct {
		Path   string      `json:"path"`
		Offset json.Number `json:"offset"`
		Length json.Number `json:"length"`
		// Raw asks fs.read for a binaryReply.
		Raw bool `json:"raw"`
	}
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	switch op {
	case "fs.roots":
		roots := h.fileRoots()
		if roots == nil {
			roots = []fileRoot{}
		}
		return roots, nil
	case "fs.stat":
		path, err := h.resolveFile(args.Path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		info, err := path.stat("")
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, nil
			}
			return nil, rootError(err)
		}
		return fileEntry(filepath.Base(path.clean), path.clean, info), nil
	case "fs.list":
		path, err := h.resolveFile(args.Path)
		if err != nil {
			return nil, notFoundHostError(err)
		}
		return listDir(path)
	case "fs.read":
		offset, length := int64(0), int64(maxFSRead)
		var err error
		if args.Offset != "" {
			if offset, err = args.Offset.Int64(); err != nil || offset < 0 {
				return nil, invalid("offset must be a non-negative integer")
			}
		}
		if args.Length != "" {
			if length, err = args.Length.Int64(); err != nil || length < 0 || length > maxFSRead {
				return nil, invalid("length must be 0 to %d", maxFSRead)
			}
		}
		file, info, err := h.openFile(args.Path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		data, err := readRange(file, info.Size(), offset, length)
		if err != nil {
			return nil, err
		}
		if args.Raw {
			return binaryReply(append(binary.LittleEndian.AppendUint64(make([]byte, 0, 8+len(data)), uint64(info.Size())), data...)), nil
		}
		return map[string]any{"size": info.Size(), "base64": base64.StdEncoding.EncodeToString(data)}, nil
	}
	return nil, invalid("unknown host function %q", op)
}

func listDir(path confinedPath) (any, error) {
	dir, err := path.open()
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return nil, notFoundHostError(err)
	}
	if !info.IsDir() {
		return nil, invalid("%s is not a folder", path.clean)
	}
	names, err := dir.Readdirnames(maxListEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	truncated := len(names) > maxListEntries
	if truncated {
		names = names[:maxListEntries]
	}
	sort.Strings(names)
	entries := make([]FileEntry, 0, len(names))
	for _, name := range names {
		info, err := path.stat(name)
		if err != nil {
			continue
		}
		entries = append(entries, fileEntry(name, filepath.Join(path.clean, name), info))
	}
	result := map[string]any{"entries": entries}
	if truncated {
		result["truncated"] = true
	}
	return result, nil
}

// readRange reads at most length bytes at offset. size is the size when
// the file was opened; a file that grows meanwhile is still read only up
// to length.
func readRange(file *os.File, size, offset, length int64) ([]byte, error) {
	if offset >= size {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(io.NewSectionReader(file, offset, min(length, size-offset)), length))
	if err != nil {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	return data, nil
}

// openFile opens a confined regular file (FIFOs, devices and folders are
// refused) for reading or streaming.
func (h *hostAPI) openFile(p string) (*os.File, fs.FileInfo, error) {
	path, err := h.resolveFile(p)
	if err != nil {
		return nil, nil, notFoundHostError(err)
	}
	return openRegular(path)
}

func openRegular(path confinedPath) (*os.File, fs.FileInfo, error) {
	file, err := path.open()
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, invalid("%s is not a regular file", path.clean)
	}
	return file, info, nil
}
