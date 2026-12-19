package hosted

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// server.assets: zip archives published next to the entry and served
// straight from disk (no sandbox call), with ETag, Range and a
// Content-Type from the extension.

type assetArchive struct {
	spec  AssetSpec
	file  *os.File
	files map[string]*zip.File
}

type assetStore struct {
	archives map[string]*assetArchive
	// mounts is sorted longest first.
	mounts []*assetArchive
}

// openAssets opens every declared archive under codeDir.
func openAssets(codeDir string, specs []AssetSpec) (*assetStore, error) {
	store := &assetStore{archives: map[string]*assetArchive{}}
	for _, spec := range specs {
		file, err := os.Open(filepath.Join(codeDir, filepath.FromSlash(spec.Archive)))
		if err != nil {
			store.close()
			return nil, fmt.Errorf("server.assets %s is missing: %w", spec.Archive, err)
		}
		info, err := file.Stat()
		if err == nil && info.Size() > maxAssetBytes {
			err = fmt.Errorf("larger than %d MiB", maxAssetBytes>>20)
		}
		var reader *zip.Reader
		if err == nil {
			reader, err = zip.NewReader(file, info.Size())
		}
		if err != nil {
			file.Close()
			store.close()
			return nil, fmt.Errorf("server.assets %s is not a valid zip archive: %w", spec.Archive, err)
		}
		archive := &assetArchive{spec: spec, file: file, files: map[string]*zip.File{}}
		for _, entry := range reader.File {
			name := cleanArchiveName(entry.Name)
			if name == "" || strings.HasSuffix(entry.Name, "/") || entry.FileInfo().IsDir() {
				continue
			}
			archive.files[name] = entry
		}
		store.archives[spec.Archive] = archive
		store.mounts = append(store.mounts, archive)
	}
	sort.SliceStable(store.mounts, func(i, j int) bool { return len(store.mounts[i].spec.Mount) > len(store.mounts[j].spec.Mount) })
	return store, nil
}

// cleanArchiveName normalizes a zip entry name; names that escape the
// archive root become "".
func cleanArchiveName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	// Absolute, UNC and drive-qualified names (C:/x, C:x) are refused on
	// every OS.
	if strings.HasPrefix(name, "/") || len(name) >= 2 && isLetter(name[0]) && name[1] == ':' {
		return ""
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return ""
		}
	}
	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	if name == "" || name == "." {
		return ""
	}
	return name
}

func (a *assetStore) close() {
	if a == nil {
		return
	}
	for _, archive := range a.archives {
		archive.file.Close()
	}
}

// serveMount answers GET and HEAD requests under an asset mount. It
// returns false when the request is not for an asset (the guest handles
// it).
func (a *assetStore) serveMount(w http.ResponseWriter, r *http.Request) bool {
	if a == nil || r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	for _, archive := range a.mounts {
		mount := archive.spec.Mount
		requested := r.URL.Path
		if requested+"/" == mount {
			requested = mount
		}
		rel, ok := strings.CutPrefix(requested, mount)
		if !ok {
			continue
		}
		if rel == "" || strings.HasSuffix(rel, "/") {
			rel += archive.spec.Index
		}
		name := cleanArchiveName(rel)
		if entry := archive.files[name]; entry != nil {
			serveZipEntry(w, r, http.StatusOK, entry, archive.file, "")
			return true
		}
		if archive.spec.SPA {
			if entry := archive.files[archive.spec.Index]; entry != nil {
				w.Header().Set("Cache-Control", "no-cache")
				serveZipEntry(w, r, http.StatusOK, entry, archive.file, "")
				return true
			}
		}
		return false
	}
	return false
}

// serveFile serves one named entry of an archive ({asset:{archive,path}}).
func (a *assetStore) serveFile(w http.ResponseWriter, r *http.Request, status int, archiveName, name, contentType string) error {
	if a == nil {
		return &hostError{Code: "NotFound", Message: "the server has no assets"}
	}
	archive := a.archives[archiveName]
	if archive == nil {
		return &hostError{Code: "NotFound", Message: "server.assets does not declare " + archiveName}
	}
	entry := archive.files[cleanArchiveName(name)]
	if entry == nil {
		return &hostError{Code: "NotFound", Message: "no such asset: " + name}
	}
	serveZipEntry(w, r, status, entry, archive.file, contentType)
	return nil
}

func contentTypeFor(name string) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".ttf":
		return "font/ttf"
	case ".ico":
		return "image/x-icon"
	case ".map", ".webmanifest":
		return "application/json"
	case ".vtt":
		return "text/vtt; charset=utf-8"
	}
	return mime.TypeByExtension(ext)
}

// serveZipEntry serves one entry. A guest Content-Type wins; a status
// other than 200 sends the whole entry without Range.
func serveZipEntry(w http.ResponseWriter, r *http.Request, status int, entry *zip.File, archive *os.File, contentType string) {
	if contentType == "" {
		contentType = contentTypeFor(entry.Name)
	}
	content, err := zipEntryReader(entry, archive)
	if err != nil {
		http.Error(w, "the asset could not be read", http.StatusInternalServerError)
		return
	}
	defer content.Close()
	modified := entry.Modified
	if modified.IsZero() || modified.Before(time.Unix(1, 0)) {
		modified = time.Time{}
	}
	serveContent(w, r, status, contentType, fmt.Sprintf(`"%08x-%x"`, entry.CRC32, entry.UncompressedSize64), modified, int64(entry.UncompressedSize64), content)
}

type readSeekCloser interface {
	io.ReadSeeker
	io.Closer
}

// zipEntryReader returns a seekable reader: a section of the archive for
// stored entries, or a decompressor that restarts on backward seeks.
func zipEntryReader(entry *zip.File, archive *os.File) (readSeekCloser, error) {
	size := int64(entry.UncompressedSize64)
	if entry.Method == zip.Store {
		offset, err := entry.DataOffset()
		if err != nil {
			return nil, err
		}
		return nopCloser{io.NewSectionReader(archive, offset, size)}, nil
	}
	return &inflatingSeeker{entry: entry, size: size}, nil
}

type nopCloser struct{ io.ReadSeeker }

func (nopCloser) Close() error { return nil }

type inflatingSeeker struct {
	entry  *zip.File
	size   int64
	pos    int64 // logical position
	reader io.ReadCloser
	at     int64 // position of reader
}

func (s *inflatingSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = s.pos + offset
	case io.SeekEnd:
		next = s.size + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative position")
	}
	s.pos = next
	return next, nil
}

func (s *inflatingSeeker) Read(p []byte) (int, error) {
	if s.pos >= s.size {
		return 0, io.EOF
	}
	if s.reader == nil || s.at > s.pos {
		if s.reader != nil {
			s.reader.Close()
		}
		reader, err := s.entry.Open()
		if err != nil {
			return 0, err
		}
		s.reader, s.at = reader, 0
	}
	if s.at < s.pos {
		skipped, err := io.CopyN(io.Discard, s.reader, s.pos-s.at)
		s.at += skipped
		if err != nil {
			return 0, err
		}
	}
	n, err := s.reader.Read(p)
	s.at += int64(n)
	s.pos += int64(n)
	return n, err
}

func (s *inflatingSeeker) Close() error {
	if s.reader != nil {
		return s.reader.Close()
	}
	return nil
}
