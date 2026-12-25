package hosted

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const exampleStore = "acme/notes-server"

func TestSnapshotRoundTripAndMigration(t *testing.T) {
	d := newFakeDyner(t, notesManifest(), notesSource)
	m := newTestManager(t, d, t.TempDir(), nil)
	entry, err := m.Install(context.Background(), exampleStore)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := m.get(exampleStore)
	host := s.currentHost()
	if _, err = host.blobPut("img", []byte("abc"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	db, err := host.database()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(context.Background(), "INSERT INTO notes(owner,text) VALUES('a','first')"); err != nil {
		t.Fatal(err)
	}
	session := "assistant/sessions/" + strings.Repeat("a", 32)
	dir := filepath.Join(host.dataDir, session)
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{"session.json": `{"native":{"codex":"private"},"title":"test"}`, "events.jsonl": "event\n", "ignore.txt": "private"} {
		if err = os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	backup, err := m.Backup(exampleStore)
	if err != nil {
		t.Fatal(err)
	}
	list, err := m.Snapshots(exampleStore)
	if err != nil || len(list) != 1 || list[0] != backup {
		t.Fatal(list, err)
	}
	path := filepath.Join(s.snapshotDir(), backup.ID+".zip")
	z, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range z.File {
		if f.Name != "snapshot.json" && !snapshotPath(f.Name) {
			t.Fatal(f.Name)
		}
	}
	z.Close()
	if _, err = m.Restore(exampleStore, "../state"); err == nil {
		t.Fatal("accepted path")
	}
	if _, err = s.currentHost().blobDelete("img"); err != nil {
		t.Fatal(err)
	}
	db, _ = s.currentHost().database()
	if _, err = db.ExecContext(context.Background(), "delete from notes"); err != nil {
		t.Fatal(err)
	}
	prev, err := m.Restore(exampleStore, backup.ID)
	if err != nil || prev.ID == "" {
		t.Fatal(prev, err)
	}
	check := func(s *server, id string) {
		t.Helper()
		if !s.isActive() || s.entry().InstanceID != id {
			t.Fatal(s.entry())
		}
		h := s.currentHost()
		db, err := h.database()
		if err != nil {
			t.Fatal(err)
		}
		var text string
		if err = db.QueryRowContext(context.Background(), "SELECT text FROM notes").Scan(&text); err != nil || text != "first" {
			t.Fatal(text, err)
		}
		for rel, expect := range map[string]string{"blobs/data/img": "abc", session + "/events.jsonl": "event\n", session + "/session.json": "{\"title\":\"test\"}\n"} {
			if b, e := os.ReadFile(filepath.Join(h.dataDir, rel)); e != nil || string(b) != expect {
				t.Fatal(rel, string(b), e)
			}
		}
	}
	check(s, entry.InstanceID)
	target := newTestManager(t, d, t.TempDir(), nil)
	next, err := target.Install(context.Background(), exampleStore)
	if err != nil || entry.InstanceID == next.InstanceID {
		t.Fatal(next, err)
	}
	dest, _ := target.get(exampleStore)
	if err = os.MkdirAll(dest.snapshotDir(), 0700); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	file := filepath.Join(dest.snapshotDir(), filepath.Base(path))
	if err = os.WriteFile(file, b, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = target.Restore(exampleStore, backup.ID); err != nil {
		t.Fatal(err)
	}
	check(dest, next.InstanceID)
	if err = os.WriteFile(file, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = target.Restore(exampleStore, backup.ID); err == nil {
		t.Fatal("accepted corrupt file")
	}
	check(dest, next.InstanceID)
}
func TestRuntimeRequirements(t *testing.T) {
	manifest := notesManifest()
	block := manifest["server"].(map[string]any)
	block["minAgentVersion"] = "0.1.9"
	block["requires"] = []any{"runtime.js", "snapshots.v1"}
	d := newFakeDyner(t, manifest, notesSource)
	m := newTestManager(t, d, t.TempDir(), func(o *Options) { o.AgentVersion = "0.1.10" })
	ctx := context.Background()
	before, err := m.Install(ctx, exampleStore)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{"requires": []any{"future.feature"}, "minAgentVersion": "0.2.0", "isolatedJobs": true} {
		d.mu.Lock()
		orig, exists := block[k]
		block[k] = v
		d.revision++
		d.mu.Unlock()
		after, err := m.Update(ctx, exampleStore)
		if err == nil || after.RevisionID != before.RevisionID || after.Status != StatusRunning {
			t.Fatal(k, err, after)
		}
		d.mu.Lock()
		if exists {
			block[k] = orig
		} else {
			delete(block, k)
		}
		d.mu.Unlock()
	}
	block["minAgentVersion"] = "invalid"
	if _, err = ParseSpec(block); err == nil {
		t.Fatal("invalid version")
	}
}
func TestIsolatedJobSharesDataButDoesNotBlockRequests(t *testing.T) {
	manifest := notesManifest(perm(PermJobs))
	manifest["server"].(map[string]any)["isolatedJobs"] = true
	d := newFakeDyner(t, manifest, `let local="foreground";globalThis.server={
 onStart(){host.db.exec("create table if not exists foo(x)")},
 onJob(){local="worker";host.db.exec("BEGIN IMMEDIATE");host.db.exec("insert into foo values(1)");host.log("info","worker started");let end=Date.now()+1200;while(Date.now()<end){}host.db.exec("COMMIT");return {afterMs:0}},
 handle(){return {json:{local,n:host.db.query("select count(*) as n from foo")[0].n}}}
 }`)
	m := newTestManager(t, d, t.TempDir(), func(o *Options) { o.CallBudget = 5 * time.Second })
	entry, err := m.Install(context.Background(), exampleStore)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := m.get(exampleStore)
	// Open the request connection before checking transaction visibility.
	if _, err = s.currentHost().database(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return strings.Contains(logText(s.currentHost()), "worker started") })
	url := fmt.Sprintf("http://127.0.0.1:%d/v1/value", entry.Port)
	token := d.token(t, entry.InstanceID, "acme/notes", "alice")
	read := func() int {
		_, _, b := doRequest(t, "GET", url, token, "", nil)
		var r struct {
			Local string
			N     int
		}
		if json.Unmarshal(b, &r) != nil || r.Local != "foreground" {
			t.Fatalf("response %s", b)
		}
		return r.N
	}
	if read() != 0 {
		t.Fatal("read blocked behind worker or saw uncommitted data")
	}
	waitFor(t, func() bool { return read() == 1 })
}
