package hosted

import (
	"archive/zip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Moving snapshots off and onto a machine (capability snapshots.v2). The
// archive travels through the management RPC in chunks, so the same calls
// work locally and over a remote connection.

const (
	// CapSnapshotsV2: read, upload and delete snapshots, and restore one
	// made by an older version of the server.
	CapSnapshotsV2 = "snapshots.v2"

	snapshotChunkBytes  = 1 << 20
	snapshotUploadLimit = 128 << 30
	snapshotUploadIdle  = time.Hour
	uploadPrefix        = ".upload-"
)

type SnapshotChunk struct {
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
	Base64 string `json:"base64"`
}

type snapshotUpload struct {
	mu      sync.Mutex
	storeID string
	file    *os.File
	size    int64
	written int64
	touched time.Time
	closed  bool
}

// discard closes and removes the partial file. The caller holds u.mu.
func (u *snapshotUpload) discard() {
	if u.closed {
		return
	}
	u.closed = true
	u.file.Close()
	_ = os.Remove(u.file.Name())
}

func (s *server) snapshotFile(id string) (string, error) {
	if !snapshotID.MatchString(id) {
		return "", errors.New("invalid snapshot id")
	}
	path := filepath.Join(s.snapshotDir(), id+".zip")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errors.New("that backup no longer exists")
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("expected a snapshot file")
	}
	return path, nil
}

// ReadSnapshot returns up to 1 MiB of an archive from offset.
func (m *Manager) ReadSnapshot(storeID, id string, offset, length int64) (SnapshotChunk, error) {
	var chunk SnapshotChunk
	s, err := m.get(storeID)
	if err != nil {
		return chunk, err
	}
	path, err := s.snapshotFile(id)
	if err != nil {
		return chunk, err
	}
	f, err := os.Open(path)
	if err != nil {
		return chunk, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return chunk, err
	}
	if offset < 0 || offset > info.Size() || length < 1 {
		return chunk, errors.New("invalid snapshot range")
	}
	data := make([]byte, min(length, snapshotChunkBytes, info.Size()-offset))
	if _, err = f.ReadAt(data, offset); err != nil && !errors.Is(err, io.EOF) {
		return chunk, err
	}
	return SnapshotChunk{offset, info.Size(), base64.StdEncoding.EncodeToString(data)}, nil
}

func (m *Manager) DeleteSnapshot(storeID, id string) error {
	s, err := m.get(storeID)
	if err != nil {
		return err
	}
	// Not while a restore reads it.
	s.opMu.Lock()
	defer s.opMu.Unlock()
	path, err := s.snapshotFile(id)
	if err != nil {
		return err
	}
	return os.Remove(path)
}

// BeginSnapshotUpload opens a partial archive of exactly size bytes. A server
// has one upload at a time: a new one replaces an abandoned one.
func (m *Manager) BeginSnapshotUpload(storeID string, size int64) (string, error) {
	s, err := m.get(storeID)
	if err != nil {
		return "", err
	}
	if size < 1 || size > snapshotUploadLimit {
		return "", errors.New("invalid backup file size")
	}
	dir := s.snapshotDir()
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	raw := make([]byte, 16)
	if _, err = rand.Read(raw); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw)
	m.dropUploads(func(u *snapshotUpload) bool {
		return u.storeID == storeID || time.Since(u.touched) > snapshotUploadIdle
	})
	// Partial files an earlier agent process left behind.
	if stale, e := filepath.Glob(filepath.Join(dir, uploadPrefix+"*")); e == nil {
		for _, name := range stale {
			_ = os.Remove(name)
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, uploadPrefix+id), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	m.uploadMu.Lock()
	defer m.uploadMu.Unlock()
	if m.uploads == nil {
		m.uploads = map[string]*snapshotUpload{}
	}
	m.uploads[id] = &snapshotUpload{storeID: storeID, file: f, size: size, touched: time.Now()}
	return id, nil
}

func (m *Manager) dropUploads(match func(*snapshotUpload) bool) {
	m.uploadMu.Lock()
	defer m.uploadMu.Unlock()
	for id, u := range m.uploads {
		u.mu.Lock()
		if match(u) {
			u.discard()
			delete(m.uploads, id)
		}
		u.mu.Unlock()
	}
}

func (m *Manager) upload(storeID, id string) (*snapshotUpload, error) {
	m.uploadMu.Lock()
	defer m.uploadMu.Unlock()
	if u := m.uploads[id]; u != nil && u.storeID == storeID {
		return u, nil
	}
	return nil, errors.New("that upload has ended; start it again")
}

// WriteSnapshotUpload appends one chunk at offset and returns how much has
// arrived. Sending the last chunk again is harmless, for a lost reply.
func (m *Manager) WriteSnapshotUpload(storeID, id string, offset int64, encoded string) (int64, error) {
	u, err := m.upload(storeID, id)
	if err != nil {
		return 0, err
	}
	if len(encoded) > base64.StdEncoding.EncodedLen(snapshotChunkBytes) {
		return 0, errors.New("backup chunk is too large")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) == 0 {
		return 0, errors.New("invalid backup chunk")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return 0, errors.New("that upload has ended; start it again")
	}
	u.touched = time.Now()
	end := offset + int64(len(data))
	if offset >= 0 && offset < u.written && end == u.written {
		return u.written, nil
	}
	if offset != u.written || end > u.size {
		return 0, fmt.Errorf("backup chunk is out of place (expected offset %d)", u.written)
	}
	if _, err = u.file.WriteAt(data, offset); err != nil {
		return 0, err
	}
	u.written = end
	return u.written, nil
}

func (m *Manager) CancelSnapshotUpload(storeID, id string) error {
	u, err := m.upload(storeID, id)
	if err != nil {
		return nil // already gone
	}
	m.dropUploads(func(other *snapshotUpload) bool { return other == u })
	return nil
}

// FinishSnapshotUpload checks the archive and files it with the server's
// other snapshots. Nothing is restored.
func (m *Manager) FinishSnapshotUpload(storeID, id string) (Snapshot, error) {
	var result Snapshot
	s, err := m.get(storeID)
	if err != nil {
		return result, err
	}
	u, err := m.upload(storeID, id)
	if err != nil {
		return result, err
	}
	defer m.dropUploads(func(other *snapshotUpload) bool { return other == u })
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return result, errors.New("that upload has ended; start it again")
	}
	if u.written != u.size {
		return result, fmt.Errorf("the upload is incomplete (%d of %d bytes)", u.written, u.size)
	}
	hash := sha256.New()
	if _, err = io.Copy(hash, io.NewSectionReader(u.file, 0, u.size)); err != nil {
		return result, err
	}
	z, err := zip.NewReader(u.file, u.size)
	if err != nil {
		return result, errors.New("that file is not a server backup")
	}
	meta, err := readHeader(z)
	if err != nil {
		return result, errors.New("that file is not a server backup")
	}
	if meta.StoreID != storeID {
		return result, fmt.Errorf("that backup is for %q, not %s", meta.StoreID, storeID)
	}
	if err = checkSnapshotEntries(z, u.size); err != nil {
		return result, err
	}
	if err = u.file.Sync(); err != nil {
		return result, err
	}
	if err = u.file.Close(); err != nil {
		return result, err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if err = os.Rename(u.file.Name(), filepath.Join(s.snapshotDir(), digest+".zip")); err != nil {
		return result, err
	}
	u.closed = true
	return meta.snapshot(digest, u.size), nil
}

// checkSnapshotEntries refuses archives that hold anything but known data
// files, stored uncompressed.
func checkSnapshotEntries(z *zip.Reader, size int64) error {
	seen := map[string]bool{}
	for _, file := range z.File {
		name := file.Name
		if seen[name] || !file.Mode().IsRegular() || name != "snapshot.json" && !snapshotPath(name) {
			return fmt.Errorf("invalid snapshot entry %q", name)
		}
		seen[name] = true
		if name != "snapshot.json" && (file.Method != zip.Store || file.UncompressedSize64 > uint64(size)) {
			return errors.New("invalid snapshot member size or encoding")
		}
	}
	return nil
}

// restorableVersion allows a snapshot from the installed version or an older
// one: the server migrates that data when it starts, as it does after an
// update. Data from a newer version could not be read.
func restorableVersion(snapshot, installed string) error {
	if snapshot == installed {
		return nil
	}
	if !releasePattern.MatchString(snapshot) || !releasePattern.MatchString(installed) {
		return fmt.Errorf("this backup needs version %s of the server (installed: %s)", snapshot, installed)
	}
	if slices.Compare(versionParts(snapshot), versionParts(installed)) > 0 {
		return fmt.Errorf("this backup was made with version %s; update the server first (installed: %s)", snapshot, installed)
	}
	return nil
}

// SnapshotFolder is where storeID's archives are kept on this machine.
func (m *Manager) SnapshotFolder(storeID string) string {
	if !ValidStoreID(storeID) {
		return ""
	}
	return filepath.Join(m.opts.StateDir, "hosted-snapshots", filepath.FromSlash(strings.TrimSpace(storeID)))
}
