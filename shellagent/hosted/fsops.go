package hosted

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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
	real string
}

// fileRoots returns the configured roots that exist, with their resolved
// real paths.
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
		if !filepath.IsAbs(root) {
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
		roots = append(roots, fileRoot{Path: clean, Name: name, real: real})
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

// resolveFile confines p to the roots. It returns the cleaned path (the
// name the guest uses) and the real path to open. A path that does not
// exist returns an error wrapping fs.ErrNotExist once its lexical form is
// inside a root.
func (h *hostAPI) resolveFile(p string) (clean, real string, err error) {
	if !h.spec.Has(PermFiles) {
		return "", "", denied(PermFiles)
	}
	if p == "" || strings.ContainsRune(p, 0) || !filepath.IsAbs(p) {
		return "", "", invalid("path must be an absolute path")
	}
	clean = filepath.Clean(p)
	roots := h.fileRoots()
	real, err = filepath.EvalSymlinks(clean)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			for _, root := range roots {
				if within(root.Path, clean) || within(root.real, clean) {
					return clean, "", &notFoundError{path: clean}
				}
			}
		}
		return "", "", errOutsideRoots
	}
	for _, root := range roots {
		if within(root.real, real) {
			return clean, real, nil
		}
	}
	return "", "", errOutsideRoots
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
		clean, real, err := h.resolveFile(args.Path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(real)
		if err != nil {
			return nil, nil
		}
		return fileEntry(filepath.Base(clean), clean, info), nil
	case "fs.list":
		clean, real, err := h.resolveFile(args.Path)
		if err != nil {
			return nil, notFoundHostError(err)
		}
		return listDir(clean, real)
	case "fs.read":
		clean, real, err := h.resolveFile(args.Path)
		if err != nil {
			return nil, notFoundHostError(err)
		}
		offset, length := int64(0), int64(maxFSRead)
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
		return readRange(clean, real, offset, length)
	}
	return nil, invalid("unknown host function %q", op)
}

func listDir(clean, real string) (any, error) {
	dir, err := os.Open(real)
	if err != nil {
		return nil, notFoundHostError(err)
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return nil, notFoundHostError(err)
	}
	if !info.IsDir() {
		return nil, invalid("%s is not a folder", clean)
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
		// Stat follows symlinks; a link that leaves the roots is still
		// listed, but resolveFile refuses to open it.
		info, err := os.Stat(filepath.Join(real, name))
		if err != nil {
			continue
		}
		entries = append(entries, fileEntry(name, filepath.Join(clean, name), info))
	}
	result := map[string]any{"entries": entries}
	if truncated {
		result["truncated"] = true
	}
	return result, nil
}

func readRange(clean, real string, offset, length int64) (any, error) {
	file, err := os.Open(real)
	if err != nil {
		return nil, notFoundHostError(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	if info.IsDir() {
		return nil, invalid("%s is a folder", clean)
	}
	size := info.Size()
	if offset >= size {
		return map[string]any{"size": size, "base64": ""}, nil
	}
	buffer := make([]byte, min(length, size-offset))
	n, err := file.ReadAt(buffer, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	return map[string]any{"size": size, "base64": base64.StdEncoding.EncodeToString(buffer[:n])}, nil
}

// openFile opens a confined regular file for streaming.
func (h *hostAPI) openFile(p string) (*os.File, fs.FileInfo, error) {
	_, real, err := h.resolveFile(p)
	if err != nil {
		return nil, nil, notFoundHostError(err)
	}
	file, err := os.Open(real)
	if err != nil {
		return nil, nil, notFoundHostError(err)
	}
	info, err := file.Stat()
	if err != nil || info.IsDir() {
		file.Close()
		return nil, nil, invalid("%s is not a file", p)
	}
	return file, info, nil
}
