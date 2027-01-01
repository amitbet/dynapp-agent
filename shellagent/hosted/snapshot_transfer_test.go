package hosted

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"
)

func countNotes(t *testing.T, m *Manager) int {
	t.Helper()
	s, _ := m.get(exampleStore)
	db, err := s.currentHost().database()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err = db.QueryRowContext(context.Background(), "SELECT count(*) FROM notes").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func addNote(t *testing.T, m *Manager) {
	t.Helper()
	s, _ := m.get(exampleStore)
	db, err := s.currentHost().database()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(context.Background(), "INSERT INTO notes(owner,text) VALUES('a','first')"); err != nil {
		t.Fatal(err)
	}
}

func readSnapshot(t *testing.T, m *Manager, id string, chunk int64) []byte {
	t.Helper()
	var out []byte
	for {
		part, err := m.ReadSnapshot(exampleStore, id, int64(len(out)), chunk)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := base64.StdEncoding.DecodeString(part.Base64)
		out = append(out, data...)
		if int64(len(out)) >= part.Size {
			return out
		}
	}
}

func uploadSnapshot(m *Manager, data []byte, chunk int) (Snapshot, error) {
	id, err := m.BeginSnapshotUpload(exampleStore, int64(len(data)))
	if err != nil {
		return Snapshot{}, err
	}
	for at := 0; at < len(data); at += chunk {
		part := base64.StdEncoding.EncodeToString(data[at:min(at+chunk, len(data))])
		// Twice: a lost reply makes the client send a chunk again.
		for range 2 {
			if _, err = m.WriteSnapshotUpload(exampleStore, id, int64(at), part); err != nil {
				return Snapshot{}, err
			}
		}
	}
	return m.FinishSnapshotUpload(exampleStore, id)
}

func TestSnapshotMovesToANewerServerOnAnotherMachine(t *testing.T) {
	d := newFakeDyner(t, notesManifest(), notesSource)
	ctx := context.Background()
	source := newTestManager(t, d, t.TempDir(), nil)
	if _, err := source.Install(ctx, exampleStore); err != nil {
		t.Fatal(err)
	}
	addNote(t, source)
	backup, err := source.Backup(exampleStore)
	if err != nil {
		t.Fatal(err)
	}
	archive := readSnapshot(t, source, backup.ID, 1000)
	if int64(len(archive)) != backup.Bytes {
		t.Fatal(len(archive), backup.Bytes)
	}

	d.revision = 2 // the other machine installs the next version
	target := newTestManager(t, d, t.TempDir(), nil)
	if _, err = target.Install(ctx, exampleStore); err != nil {
		t.Fatal(err)
	}
	received, err := uploadSnapshot(target, archive, 1000)
	if err != nil || received != backup {
		t.Fatal(received, err)
	}
	if countNotes(t, target) != 0 {
		t.Fatal("uploading restored it")
	}
	safety, err := target.Restore(exampleStore, received.ID)
	if err != nil || safety.Reason != "restore" {
		t.Fatal(safety, err)
	}
	if countNotes(t, target) != 1 {
		t.Fatal("not restored")
	}

	// The other way round, the data is from a newer version.
	newer, err := target.Backup(exampleStore)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = uploadSnapshot(source, readSnapshot(t, target, newer.ID, snapshotChunkBytes), 4096); err != nil {
		t.Fatal(err)
	}
	if _, err = source.Restore(exampleStore, newer.ID); err == nil || !strings.Contains(err.Error(), "update the server first") {
		t.Fatal(err)
	}

	list, err := target.Snapshots(exampleStore)
	if err != nil || len(list) != 3 || list[0].ID != newer.ID {
		t.Fatal(list, err)
	}
	if err = target.DeleteSnapshot(exampleStore, newer.ID); err != nil {
		t.Fatal(err)
	}
	if err = target.DeleteSnapshot(exampleStore, newer.ID); err == nil {
		t.Fatal("deleted twice")
	}
	if list, _ = target.Snapshots(exampleStore); len(list) != 2 {
		t.Fatal(list)
	}
}

func TestLegacySnapshotPreservesSettings(t *testing.T) {
	d := newFakeDyner(t, notesManifest(), notesSource)
	m := newTestManager(t, d, t.TempDir(), nil)
	if _, err := m.Install(context.Background(), exampleStore); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	w, _ := z.Create("snapshot.json")
	_, _ = w.Write([]byte(`{"format":1,"storeId":"acme/notes-server","version":"0.1.0"}`))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetConfig(exampleStore, map[string]any{"greeting": "keep"}); err != nil {
		t.Fatal(err)
	}
	legacy, err := uploadSnapshot(m, b.Bytes(), 64)
	if err != nil || legacy.Settings {
		t.Fatal(legacy, err)
	}
	if _, err = m.Restore(exampleStore, legacy.ID); err != nil {
		t.Fatal(err)
	}
	view, err := m.GetConfig(exampleStore)
	if err != nil || view.Values["greeting"] != "keep" {
		t.Fatal(view, err)
	}
}

func TestSnapshotUploadRefusals(t *testing.T) {
	d := newFakeDyner(t, notesManifest(), notesSource)
	m := newTestManager(t, d, t.TempDir(), nil)
	if _, err := m.Install(context.Background(), exampleStore); err != nil {
		t.Fatal(err)
	}
	archive := func(header, name string) []byte {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		w, _ := z.Create("snapshot.json")
		_, _ = w.Write([]byte(header))
		if name != "" {
			w, _ = z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
			_, _ = w.Write([]byte("x"))
		}
		_ = z.Close()
		return b.Bytes()
	}
	good := `{"format":1,"storeId":"acme/notes-server","version":"0.1.0"}`
	for name, data := range map[string][]byte{
		"not a zip":     []byte("hello"),
		"no header":     archive("{}", ""),
		"another store": archive(strings.ReplaceAll(good, "acme", "evil"), ""),
		"traversal":     archive(good, "../../install.json"),
		"identity":      archive(good, "dynapp-server-key.pem"),
	} {
		if _, err := uploadSnapshot(m, data, 64); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	id, err := m.BeginSnapshotUpload(exampleStore, 10)
	if err != nil {
		t.Fatal(err)
	}
	part := base64.StdEncoding.EncodeToString([]byte("12345"))
	if _, err = m.WriteSnapshotUpload(exampleStore, id, 5, part); err == nil {
		t.Error("accepted a gap")
	}
	if _, err = m.WriteSnapshotUpload(exampleStore, id, 0, part); err != nil {
		t.Error(err)
	}
	if _, err = m.FinishSnapshotUpload(exampleStore, id); err == nil {
		t.Error("finished a partial upload")
	}
	first, _ := m.BeginSnapshotUpload(exampleStore, 10)
	second, _ := m.BeginSnapshotUpload(exampleStore, 10)
	if _, err = m.WriteSnapshotUpload(exampleStore, first, 0, part); err == nil {
		t.Error("the replaced upload still works")
	}
	if err = m.CancelSnapshotUpload(exampleStore, second); err != nil {
		t.Error(err)
	}
	if _, err = m.BeginSnapshotUpload(exampleStore, snapshotUploadLimit+1); err == nil {
		t.Error("accepted any size")
	}
	if _, err = m.ReadSnapshot(exampleStore, "../install", 0, 10); err == nil {
		t.Error("read a path")
	}
	left, _ := os.ReadDir(m.SnapshotFolder(exampleStore))
	if len(left) != 0 {
		t.Error("left files behind", left)
	}
}
