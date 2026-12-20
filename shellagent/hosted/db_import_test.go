package hosted

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sourceDatabase(t *testing.T, rows int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.sqlite3")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE photos(id INTEGER PRIMARY KEY, path TEXT);
		WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < ?) INSERT INTO photos SELECT i, 'p' || i FROM s`, rows); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImportDatabase(t *testing.T) {
	manifest := notesManifest()
	manifest["server"].(map[string]any)["permissions"].([]any)[0].(map[string]any)["databases"] = []any{"catalog"}
	d := newFakeDyner(t, manifest, notesSource)
	state := t.TempDir()
	m := newTestManager(t, d, state, nil)
	if _, err := m.Install(context.Background(), exampleStore); err != nil {
		t.Fatal(err)
	}
	source := sourceDatabase(t, 500)
	ctx := context.Background()
	opts := ImportOptions{StateDir: state, StoreID: exampleStore, Database: "catalog", Source: source}
	if _, err := ImportDatabase(ctx, opts); err == nil || !strings.Contains(err.Error(), "running") {
		t.Fatalf("imported into a running server: %v", err)
	}
	if _, err := m.StopServer(exampleStore); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []ImportOptions{
		{StateDir: state, StoreID: exampleStore, Database: "undeclared", Source: source},
		{StateDir: state, StoreID: "acme/missing", Database: "catalog", Source: source},
		{StateDir: state, StoreID: "../x", Database: "catalog", Source: source},
		{StateDir: state, StoreID: exampleStore, Database: "catalog", Source: filepath.Join(t.TempDir(), "none")},
	} {
		if _, err := ImportDatabase(ctx, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	notSQLite := filepath.Join(t.TempDir(), "junk.sqlite")
	_ = os.WriteFile(notSQLite, []byte("not a database at all, just some text"), 0o600)
	if _, err := ImportDatabase(ctx, ImportOptions{StateDir: state, StoreID: exampleStore, Database: "catalog", Source: notSQLite}); err == nil {
		t.Fatal("imported a non-SQLite file")
	}
	result, err := ImportDatabase(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Bytes == 0 || !strings.HasSuffix(filepath.ToSlash(result.Path), "data/databases/catalog.sqlite") {
		t.Fatal(result)
	}
	// A second import must be explicit.
	if _, err := ImportDatabase(ctx, opts); err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Fatal(err)
	}
	opts.Replace, opts.Source = true, sourceDatabase(t, 700)
	if _, err := ImportDatabase(ctx, opts); err != nil {
		t.Fatal(err)
	}
	// "main" replaces db.sqlite the same way.
	if _, err := ImportDatabase(ctx, ImportOptions{StateDir: state, StoreID: exampleStore, Database: "main", Source: source, Replace: true}); err != nil {
		t.Fatal(err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(result.Path), "*.import-*"))
	if len(leftovers) != 0 {
		t.Fatal(leftovers)
	}
	if _, err := m.StartServer(exampleStore); err != nil {
		t.Fatal(err)
	}
	s, _ := m.get(exampleStore)
	h := s.currentHost()
	c := openConn(t, h, map[string]any{"main": "catalog", "attach": []string{"main"}})
	raw := h.mustCall(t, "db.query", map[string]any{"conn": c, "typed": true, "sql": "SELECT (SELECT count(*) FROM photos), (SELECT count(*) FROM store.photos)"})
	if !strings.Contains(string(raw), `[[700,500]]`) {
		t.Fatal(string(raw))
	}
}
