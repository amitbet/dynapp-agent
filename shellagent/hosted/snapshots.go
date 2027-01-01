package hosted

import (
	"archive/zip"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/amitbet/dynapp-agent/serverkit"
)

type Snapshot struct {
	Settings  bool   `json:"settings,omitempty"`
	ID        string `json:"id"`
	StoreID   string `json:"storeId"`
	Version   string `json:"version"`
	CreatedAt int64  `json:"createdAt"`
	Bytes     int64  `json:"bytes"`
	// Reason is "restore" for the safety copy a restore makes, else "".
	Reason string `json:"reason,omitempty"`
}
type snapshotHeader struct {
	Settings  map[string]snapshotSetting `json:"settings,omitempty"`
	Format    int                        `json:"format"`
	StoreID   string                     `json:"storeId"`
	Version   string                     `json:"version"`
	CreatedAt int64                      `json:"createdAt"`
	Reason    string                     `json:"reason,omitempty"`
}

func (h snapshotHeader) snapshot(id string, bytes int64) Snapshot {
	reason := ""
	if h.Reason == snapshotReasonRestore {
		reason = h.Reason
	}
	return Snapshot{Settings: h.Settings != nil, ID: id, StoreID: h.StoreID, Version: h.Version, CreatedAt: h.CreatedAt, Bytes: bytes, Reason: reason}
}

const snapshotReasonRestore = "restore"

var snapshotID = regexp.MustCompile("^[a-f0-9]{64}$")
var sessionPath = regexp.MustCompile(`^assistant/sessions/[a-f0-9]{32}/(session\.json|events\.jsonl)$`)

func snapshotPath(p string) bool {
	if !fs.ValidPath(p) || !filepath.IsLocal(filepath.FromSlash(p)) {
		return false
	}
	if p == "db.sqlite" || sessionPath.MatchString(p) || snapshotDatabase(p) {
		return true
	}
	for _, prefix := range []string{"blobs/data/", "blobs/meta/"} {
		if key, ok := strings.CutPrefix(p, prefix); ok {
			if prefix == "blobs/meta/" {
				var found bool
				key, found = strings.CutSuffix(key, ".json")
				if !found {
					return false
				}
			}
			return key != "." && key != ".." && blobKeyPattern.MatchString(key)
		}
	}
	return false
}
func (s *server) snapshotDir() string {
	return filepath.Join(s.m.opts.StateDir, "hosted-snapshots", s.storeID)
}
func (s *server) recoverSwap() error {
	data := filepath.Join(s.dir, "data")
	prev := data + ".previous"
	if _, err := os.Stat(prev); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	previousConfig := filepath.Join(s.dir, "config.previous")
	if err := os.Rename(previousConfig, filepath.Join(s.dir, "config.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := os.Stat(data); errors.Is(err, fs.ErrNotExist) {
		return os.Rename(prev, data)
	} else if err != nil {
		return err
	}
	// An interrupted restore did not commit. Keep the candidate for
	// inspection and return to the previous consistent data set.
	failed, err := os.MkdirTemp(s.dir, ".interrupted-*")
	if err != nil {
		return err
	}
	if err = keepDisk(data, prev); err != nil {
		return err
	}
	if err = os.Rename(data, filepath.Join(failed, "data")); err != nil {
		return err
	}
	return os.Rename(prev, data)
}

func copySnapshotFile(dst io.Writer, src io.Reader, session bool) error {
	if session {
		// Native CLI resume handles belong to the source machine. The host can
		// reconstruct a follow-up from the canonical events instead.
		b, err := io.ReadAll(io.LimitReader(src, 16<<20+1))
		if err != nil {
			return err
		}
		var meta map[string]json.RawMessage
		if len(b) > 16<<20 || json.Unmarshal(b, &meta) != nil || meta == nil {
			return errors.New("invalid assistant session")
		}
		delete(meta, "native")
		return json.NewEncoder(dst).Encode(meta)
	}
	_, err := io.Copy(dst, src)
	return err
}

// Only committed application data is portable. No code, raw config, identity,
// logs, temporary downloads or provider scratch files are archived.
func (s *server) saveSnapshot(reason string) (Snapshot, error) {
	var result Snapshot
	dir := s.snapshotDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return result, err
	}
	tmp, err := os.CreateTemp(dir, ".writing-*")
	if err != nil {
		return result, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	hash := sha256.New()
	z := zip.NewWriter(io.MultiWriter(tmp, hash))
	meta := snapshotHeader{Format: 1, StoreID: s.storeID, Version: s.entry().Version, CreatedAt: time.Now().UnixMilli(), Reason: reason}
	settings, err := s.snapshotSettings()
	if err != nil {
		return result, err
	}
	if len(settings) > 0 {
		meta.Format = 2
		meta.Settings = settings
	}
	header, err := json.Marshal(meta)
	if err != nil || len(header) > maxSnapshotHeader {
		return result, errors.New("cannot encode snapshot settings")
	}
	w, err := z.Create("snapshot.json")
	if err != nil {
		return result, err
	}
	if _, err = w.Write(header); err != nil {
		return result, err
	}
	data := filepath.Join(s.dir, "data")
	if _, err = os.Stat(data); errors.Is(err, fs.ErrNotExist) {
		err = os.MkdirAll(data, 0700)
	}
	if err != nil {
		return result, err
	}
	// Last SQLite connection is closed. Never silently omit a hot WAL.
	for _, name := range sqliteFiles(data) {
		for _, suffix := range []string{"-wal", "-journal"} {
			info, e := os.Stat(filepath.Join(data, filepath.FromSlash(name)+suffix))
			if e == nil && info.Size() > 0 {
				return result, errors.New("database has an uncheckpointed journal")
			}
			if e != nil && !errors.Is(e, fs.ErrNotExist) {
				return result, e
			}
		}
	}
	err = filepath.WalkDir(data, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if path == filepath.Join(data, diskFolderName) || path == filepath.Join(data, diskStagingName) {
			// server.disk is not part of snapshots (see keepDisk), nor
			// are its unfinished host-written files.
			return fs.SkipDir
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("unexpected symlink in server data")
		}
		if d.IsDir() {
			return nil
		}
		rel, e := filepath.Rel(data, path)
		if e != nil {
			return e
		}
		name := filepath.ToSlash(rel)
		if !snapshotPath(name) {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("unexpected special file")
		}
		f, e := os.Open(path)
		if e != nil {
			return e
		}
		defer f.Close()
		writer, e := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if e != nil {
			return e
		}
		return copySnapshotFile(writer, f, strings.HasSuffix(name, "/session.json"))
	})
	if err != nil {
		return result, err
	}
	if err = z.Close(); err != nil {
		return result, err
	}
	if err = tmp.Sync(); err != nil {
		return result, err
	}
	info, err := tmp.Stat()
	if err != nil {
		return result, err
	}
	if err = tmp.Close(); err != nil {
		return result, err
	}
	result = meta.snapshot(hex.EncodeToString(hash.Sum(nil)), info.Size())
	return result, os.Rename(tmp.Name(), filepath.Join(dir, result.ID+".zip"))
}

const maxSnapshotHeader = 8 << 20

func readHeader(z *zip.Reader) (snapshotHeader, error) {
	var meta snapshotHeader
	f, err := z.Open("snapshot.json")
	if err != nil {
		return meta, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSnapshotHeader+1))
	if err != nil || len(b) > maxSnapshotHeader || json.Unmarshal(b, &meta) != nil || (meta.Format != 1 && meta.Format != 2) || (meta.Format == 2) != (meta.Settings != nil) {
		return meta, errors.New("invalid snapshot header")
	}
	return meta, nil
}

// Snapshots lists storeID's archives, newest first.
func (m *Manager) Snapshots(storeID string) ([]Snapshot, error) {
	s, e := m.get(storeID)
	if e != nil {
		return nil, e
	}
	out := []Snapshot{}
	files, e := os.ReadDir(s.snapshotDir())
	if errors.Is(e, fs.ErrNotExist) {
		return out, nil
	}
	if e != nil {
		return nil, e
	}
	for _, f := range files {
		id, ok := strings.CutSuffix(f.Name(), ".zip")
		if !ok || !snapshotID.MatchString(id) || !f.Type().IsRegular() {
			continue
		}
		z, e := zip.OpenReader(filepath.Join(s.snapshotDir(), f.Name()))
		if e != nil {
			continue
		}
		meta, e := readHeader(&z.Reader)
		z.Close()
		st, statErr := f.Info()
		if e == nil && statErr == nil && meta.StoreID == storeID {
			out = append(out, meta.snapshot(id, st.Size()))
		}
	}
	slices.SortFunc(out, func(a, b Snapshot) int { return cmp.Compare(b.CreatedAt, a.CreatedAt) })
	return out, nil
}

func (s *server) extractSnapshot(id, stage string, settings *map[string]snapshotSetting) error {
	path, err := s.snapshotFile(id)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, f)
	if err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != id {
		return errors.New("snapshot digest mismatch")
	}
	z, err := zip.NewReader(f, size)
	if err != nil {
		return err
	}
	meta, err := readHeader(z)
	if err != nil {
		return err
	}
	if meta.StoreID != s.storeID {
		return errors.New("that backup is for another server")
	}
	if err = restorableVersion(meta.Version, s.entry().Version); err != nil {
		return err
	}
	if err = checkSnapshotEntries(z, size); err != nil {
		return err
	}
	*settings = meta.Settings
	quota := s.packageSpec().Server.BlobQuotaBytes()
	seen := map[string]bool{}
	for _, file := range z.File {
		name := file.Name
		seen[name] = true
		if name == "snapshot.json" {
			continue
		}
		if strings.HasPrefix(name, "blobs/data/") {
			quota -= int64(file.UncompressedSize64)
			if quota < 0 {
				return errors.New("snapshot exceeds blob quota")
			}
		}
		target := filepath.Join(stage, filepath.FromSlash(name))
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		r, e := file.Open()
		if e != nil {
			return e
		}
		out, e := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			r.Close()
			return e
		}
		e = copySnapshotFile(out, r, strings.HasSuffix(name, "/session.json"))
		err = errors.Join(e, r.Close(), out.Close())
		if err != nil {
			return err
		}
	}
	for name := range seen {
		if name == "db.sqlite" || snapshotDatabase(name) {
			if err := quickCheck(filepath.Join(stage, filepath.FromSlash(name))); err != nil {
				return errors.New("invalid SQLite snapshot")
			}
		}
	}
	return nil
}

// quickCheck opens an SQLite file read-only and runs PRAGMA quick_check.
func quickCheck(file string) error {
	path := filepath.ToSlash(file)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var ok string
	if err = db.QueryRowContext(context.Background(), "PRAGMA quick_check").Scan(&ok); err != nil {
		return err
	}
	if ok != "ok" {
		return errors.New("quick_check: " + ok)
	}
	return nil
}

// snapshotDatabase reports whether p is a named database (db.v2).
func snapshotDatabase(p string) bool {
	name, ok := strings.CutPrefix(p, "databases/")
	if !ok {
		return false
	}
	name, ok = strings.CutSuffix(name, ".sqlite")
	return ok && databaseNamePattern.MatchString(name)
}

// sqliteFiles lists db.sqlite and the named databases under data,
// relative and slash-separated.
func sqliteFiles(data string) []string {
	names := []string{"db.sqlite"}
	entries, _ := os.ReadDir(filepath.Join(data, "databases"))
	for _, entry := range entries {
		if name := "databases/" + entry.Name(); snapshotDatabase(name) {
			names = append(names, name)
		}
	}
	return names
}

func (m *Manager) Backup(storeID string) (snap Snapshot, err error) {
	s, err := m.get(storeID)
	if err != nil {
		return snap, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if current, e := m.get(storeID); e != nil || current != s || s.packageSpec() == nil {
		return snap, errors.New("no installed package")
	}
	if !s.isActive() {
		if err = s.recoverSwap(); err != nil {
			return snap, err
		}
	}
	if s.isActive() {
		s.stopLocked(StatusStopped, "")
		defer func() { err = errors.Join(err, s.resumeLocked()) }()
	}
	return s.saveSnapshot("")
}

// Restore returns the safety snapshot of the replaced data.
func (m *Manager) Restore(storeID, id string) (Snapshot, error) {
	return m.RestoreWithSettings(storeID, id, &SettingsReview{})
}
func (m *Manager) RestoreWithSettings(storeID, id string, review *SettingsReview) (safety Snapshot, err error) {
	if review == nil {
		review = &SettingsReview{}
	}
	*review = SettingsReview{}
	s, err := m.get(storeID)
	if err != nil {
		return safety, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if current, e := m.get(storeID); e != nil || current != s || s.packageSpec() == nil {
		return safety, errors.New("no installed package")
	}
	if !s.isActive() {
		if err = s.recoverSwap(); err != nil {
			return safety, err
		}
	}
	stage, err := os.MkdirTemp(s.dir, ".restore-*")
	if err != nil {
		return safety, err
	}
	defer os.RemoveAll(stage)
	var settings map[string]snapshotSetting
	if err = s.extractSnapshot(id, stage, &settings); err != nil {
		return safety, err
	}
	running := s.isActive()
	if running {
		s.stopLocked(StatusStopped, "")
		defer func() {
			if !s.isActive() {
				if e := s.recoverSwap(); e != nil {
					err = errors.Join(err, e)
					return
				}
				err = errors.Join(err, s.resumeLocked())
			}
		}()
	}
	if safety, err = s.saveSnapshot(snapshotReasonRestore); err != nil {
		return safety, err
	}
	data := filepath.Join(s.dir, "data")
	prev := data + ".previous"
	key, err := os.ReadFile(filepath.Join(data, serverkit.KeyFileName))
	if err == nil {
		if err = os.WriteFile(filepath.Join(stage, serverkit.KeyFileName), key, 0600); err != nil {
			return safety, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return safety, err
	}
	rollback := filepath.Join(s.dir, "config.previous")
	if err = os.Remove(rollback); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return safety, err
	}
	if err = os.Rename(data, prev); err != nil {
		return safety, err
	}
	if err = os.Rename(stage, data); err != nil {
		return safety, errors.Join(err, os.Rename(prev, data))
	}
	if err = keepDisk(prev, data); err != nil {
		return safety, errors.Join(err, os.Rename(data, stage), os.Rename(prev, data))
	}
	if err = s.applySnapshotSettings(settings, review); err != nil {
		return safety, errors.Join(err, s.recoverSwap())
	}
	if running {
		if err = s.resumeLocked(); err != nil {
			return safety, errors.Join(err, s.recoverSwap())
		}
	}
	if err = os.Rename(prev, stage); err != nil {
		if running {
			s.stopLocked(StatusStopped, "")
		}
		return safety, errors.Join(err, s.recoverSwap())
	}
	os.Remove(rollback)
	return safety, nil
}
