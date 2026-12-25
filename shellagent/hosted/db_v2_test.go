package hosted

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func dbV2Spec(t testing.TB, names ...string) *Spec {
	t.Helper()
	list := []any{}
	for _, name := range names {
		list = append(list, name)
	}
	spec, err := ParseSpec(map[string]any{
		"runtime": "wasm", "entry": "server.wasm",
		"provides":    []any{map[string]any{"api": "acme/items", "v": float64(1)}},
		"permissions": []any{perm(PermStore, "databases", list)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

func newDBHost(t testing.TB, names ...string) *hostAPI {
	t.Helper()
	dir := t.TempDir()
	h := &hostAPI{spec: dbV2Spec(t, names...), dataDir: filepath.Join(dir, "data"), log: newServerLog(filepath.Join(dir, "server.log")),
		config: func() map[string]any { return map[string]any{} }}
	t.Cleanup(func() { h.close(); h.log.Close() })
	return h
}

// call dispatches op and returns the result, or fails the test.
func (h *hostAPI) mustCall(t testing.TB, op string, args any) json.RawMessage {
	t.Helper()
	result, err := h.tryCall(op, args)
	if err != nil {
		t.Fatalf("%s %v: %v", op, args, err)
	}
	return result
}

func (h *hostAPI) tryCall(op string, args any) (json.RawMessage, *hostError) {
	payload, _ := json.Marshal(args)
	reply := h.dispatch(context.Background(), op, string(payload))
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *hostError      `json:"error"`
	}
	if err := json.Unmarshal([]byte(reply), &envelope); err != nil {
		return nil, &hostError{Code: "BadJSON", Message: reply}
	}
	if envelope.Error != nil {
		return nil, envelope.Error
	}
	return envelope.Result, nil
}

func openConn(t testing.TB, h *hostAPI, args map[string]any) int64 {
	t.Helper()
	var opened struct {
		Conn int64 `json:"conn"`
	}
	if err := json.Unmarshal(h.mustCall(t, "db.open", args), &opened); err != nil || opened.Conn <= 0 {
		t.Fatalf("open %v", err)
	}
	return opened.Conn
}

type typedPage struct {
	Columns []string            `json:"columns"`
	Types   []string            `json:"types"`
	Rows    [][]json.RawMessage `json:"rows"`
	Cursor  int64               `json:"cursor"`
}

func TestDatabasesManifest(t *testing.T) {
	spec := dbV2Spec(t, "catalog", "curation")
	if got := spec.Databases(); len(got) != 2 || !spec.HasDatabase("curation") || spec.HasDatabase("main") {
		t.Fatal(got)
	}
	for _, bad := range [][]any{{"main"}, {"temp"}, {"store"}, {"Upper"}, {"1x"}, {"a", "a"}, {"a-b"}, {strings.Repeat("a", 33)},
		{"a", "b", "c", "d", "e", "f", "g", "h", "i"}} {
		_, err := ParseSpec(map[string]any{"runtime": "wasm", "entry": "server.wasm", "provides": []any{map[string]any{"api": "acme/items", "v": float64(1)}},
			"permissions": []any{perm(PermStore, "databases", bad)}})
		if err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	if _, err := ParseSpec(map[string]any{"runtime": "wasm", "entry": "server.wasm", "provides": []any{map[string]any{"api": "acme/items", "v": float64(1)}},
		"permissions": []any{perm(PermBlobs, "databases", []any{"a"})}}); err == nil {
		t.Fatal("databases outside server.store")
	}
	// Adding a database is a new grant; removing one is not.
	if !spec.covers(dbV2Spec(t, "catalog")) || spec.covers(dbV2Spec(t, "catalog", "curation", "extra")) || !spec.covers(dbV2Spec(t, "curation", "catalog")) {
		t.Fatal("covers")
	}
}

func TestDatabaseHandlesAttach(t *testing.T) {
	h := newDBHost(t, "catalog", "curation", "ai")
	h.mustCall(t, "db.exec", map[string]any{"sql": "CREATE TABLE classic(x)"})
	h.mustCall(t, "db.exec", map[string]any{"sql": "INSERT INTO classic VALUES (42)"})
	catalog := openConn(t, h, map[string]any{"main": "catalog", "attach": []string{"curation"}})
	h.mustCall(t, "db.exec", map[string]any{"conn": catalog, "sql": "CREATE TABLE photos(id INTEGER PRIMARY KEY, path TEXT); CREATE TABLE curation.likes(photo INTEGER)"})
	h.mustCall(t, "db.exec", map[string]any{"conn": catalog, "sql": "INSERT INTO photos(path) VALUES ('a.jpg'),('b.jpg'); INSERT INTO curation.likes VALUES (2)"})
	for _, name := range []string{"catalog", "curation"} {
		if _, err := os.Stat(filepath.Join(h.dataDir, "databases", name+".sqlite")); err != nil {
			t.Fatal(err)
		}
	}
	ai := openConn(t, h, map[string]any{"main": "ai", "attach": []string{"catalog", "curation", "main"}})
	var page typedPage
	raw := h.mustCall(t, "db.query", map[string]any{"conn": ai, "typed": true,
		"sql": "SELECT p.path, (SELECT x FROM store.classic) FROM catalog.photos p JOIN curation.likes l ON l.photo = p.id"})
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Rows) != 1 || string(page.Rows[0][0]) != `"b.jpg"` || string(page.Rows[0][1]) != "42" {
		t.Fatalf("%s %v", raw, err)
	}
	// Nothing else can be attached from SQL; existing attachments still work.
	outside := filepath.Join(t.TempDir(), "outside.sqlite")
	for _, statement := range []string{
		fmt.Sprintf("ATTACH DATABASE '%s' AS other", outside),
		fmt.Sprintf("VACUUM INTO '%s'", outside),
		"DETACH DATABASE curation",
		"detach curation",
		"SELECT 1; DeTaCh catalog",
	} {
		if _, err := h.tryCall("db.exec", map[string]any{"conn": ai, "sql": statement}); err == nil {
			t.Fatalf("%s succeeded", statement)
		}
	}
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("a file outside the data folder was written")
	}
	// The default connection still refuses ATTACH too.
	if _, err := h.tryCall("db.exec", map[string]any{"sql": fmt.Sprintf("ATTACH DATABASE '%s' AS other", outside)}); err == nil {
		t.Fatal("default connection attached")
	}
	// A literal or identifier mentioning detach is fine.
	h.mustCall(t, "db.query", map[string]any{"conn": ai, "sql": `SELECT 'detach' AS "detach" -- detach`})
	h.mustCall(t, "db.query", map[string]any{"conn": ai, "sql": "SELECT count(*) FROM curation.likes"})

	// Undeclared and conflicting names.
	for _, args := range []map[string]any{{"main": "nope"}, {"attach": []string{"nope"}}, {"attach": []string{"main"}}, {"main": "ai", "attach": []string{"ai"}},
		{"attach": []string{"catalog", "catalog"}}} {
		if _, err := h.tryCall("db.open", args); err == nil {
			t.Fatalf("opened %v", args)
		}
	}
	// Read-only connections refuse writes.
	ro := openConn(t, h, map[string]any{"main": "catalog", "readOnly": true})
	if _, err := h.tryCall("db.exec", map[string]any{"conn": ro, "sql": "INSERT INTO photos(path) VALUES ('c')"}); err == nil || !strings.Contains(err.Message, "readonly") {
		t.Fatalf("read-only write: %v", err)
	}
	h.mustCall(t, "db.close", map[string]any{"conn": ro})
	if _, err := h.tryCall("db.query", map[string]any{"conn": ro, "sql": "SELECT 1"}); err == nil || err.Code != "BadConnection" {
		t.Fatalf("closed conn: %v", err)
	}
}

func TestDatabaseHandleLimitsAndReset(t *testing.T) {
	h := newDBHost(t, "a")
	var conns []int64
	for i := 0; i < maxDBHandles; i++ {
		conns = append(conns, openConn(t, h, map[string]any{"main": "a"}))
	}
	if _, err := h.tryCall("db.open", map[string]any{}); err == nil || err.Code != "LimitExceeded" {
		t.Fatalf("17th handle: %v", err)
	}
	h.mustCall(t, "db.close", map[string]any{"conn": conns[0]})
	conns[0] = openConn(t, h, map[string]any{})
	h.mustCall(t, "db.exec", map[string]any{"conn": conns[1], "sql": "CREATE TABLE t(x); BEGIN; INSERT INTO t VALUES (1)"})
	h.mustCall(t, "db.exec", map[string]any{"sql": "CREATE TABLE d(x); BEGIN; INSERT INTO d VALUES (1)"})
	h.mustCall(t, "db.query", map[string]any{"sql": "SELECT 1 UNION ALL SELECT 2", "typed": true, "pageRows": 1})
	// An isolated worker sees the open transaction and rolls it back.
	if !h.rollbackHandles() || h.rollbackHandles() {
		t.Fatal("rollbackHandles")
	}
	h.mustCall(t, "db.exec", map[string]any{"conn": conns[1], "sql": "BEGIN; INSERT INTO t VALUES (2)"})
	// A runtime restart forgets every handle and rolls back.
	h.resetDatabases()
	if len(h.namedHandles()) != 0 || len(h.dbs.cursors) != 0 {
		t.Fatal("handles survived the restart")
	}
	if _, err := h.tryCall("db.exec", map[string]any{"conn": conns[1], "sql": "SELECT 1"}); err == nil || err.Code != "BadConnection" {
		t.Fatalf("stale handle: %v", err)
	}
	// d's CREATE TABLE ran before BEGIN, so the table stays; the insert does not.
	if _, err := h.tryCall("db.query", map[string]any{"sql": "SELECT count(*) FROM d"}); err != nil {
		t.Fatal(err)
	}
	c := openConn(t, h, map[string]any{"main": "a"})
	raw := h.mustCall(t, "db.query", map[string]any{"conn": c, "sql": "SELECT count(*) FROM t", "typed": true})
	if !strings.Contains(string(raw), `"rows":[[0]]`) {
		t.Fatalf("rolled back rows remain: %s", raw)
	}
	raw = h.mustCall(t, "db.query", map[string]any{"sql": "SELECT count(*) FROM d", "typed": true})
	if !strings.Contains(string(raw), `"rows":[[0]]`) {
		t.Fatalf("default transaction not rolled back: %s", raw)
	}
}

func TestDatabaseTypedValues(t *testing.T) {
	h := newDBHost(t)
	h.mustCall(t, "db.exec", map[string]any{"sql": "CREATE TABLE v(i INTEGER, f REAL, s TEXT, b BLOB, t DATETIME, n)"})
	blob := []byte{0, 1, 2, 0xff, 0xfe}
	params := `[9007199254740993, 3.0, "line\n\"quoted\" ü", {"b":"` + base64.StdEncoding.EncodeToString(blob) + `"}, {"t":"2024-05-06T07:08:09.123456789Z"}, null]`
	h.mustCall(t, "db.exec", map[string]any{"sql": "INSERT INTO v VALUES (?,?,?,?,?,?)", "params": json.RawMessage(params)})
	h.mustCall(t, "db.exec", map[string]any{"sql": "INSERT INTO v VALUES (:i, 1e3, :s, NULL, NULL, 2.5)", "params": map[string]any{":i": -1, "s": "named"}})
	raw := h.mustCall(t, "db.query", map[string]any{"sql": "SELECT i, f, s, b, t, n FROM v ORDER BY rowid", "typed": true})
	want := `{"columns":["i","f","s","b","t","n"],"types":["INTEGER","REAL","TEXT","BLOB","DATETIME",""],"rows":[` +
		`[9007199254740993,3.0,"line\n\"quoted\" ü",{"b":"AAEC//4="},{"t":"2024-05-06T07:08:09.123456789Z"},null],` +
		`[-1,1000.0,"named",null,null,2.5]]}`
	if string(raw) != want {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
	if !json.Valid(raw) {
		t.Fatal("invalid JSON")
	}
	// Untyped output is unchanged: blobs as text or base64, times as UTC.
	raw = h.mustCall(t, "db.query", map[string]any{"sql": "SELECT i, f, b, t FROM v ORDER BY rowid LIMIT 1"})
	if string(raw) != `[{"b":"AAEC//4=","f":3,"i":9007199254740993,"t":"2024-05-06T07:08:09.123456789Z"}]` {
		t.Fatalf("untyped %s", raw)
	}
	for _, bad := range []string{`[{"x":1}]`, `[{"b":"%%%"}]`, `[{"t":"yesterday"}]`, `[[1]]`} {
		if _, err := h.tryCall("db.exec", map[string]any{"sql": "SELECT ?", "params": json.RawMessage(bad)}); err == nil || err.Code != "InvalidArgument" {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	// Floats always carry '.' or an exponent.
	for value, want := range map[float64]string{1: "1.0", -0.5: "-0.5", 1e21: "1e+21", 1e-7: "1e-07", 123456789: "1.23456789e+08"} {
		if got := string(appendTypedFloat(nil, value)); got != want {
			t.Fatalf("%v: %s", value, got)
		}
	}
	if got := string(appendJSONString(nil, "a\x01\xffb")); got != `"a\u0001`+"\uFFFD"+`b"` {
		t.Fatal(got)
	}
}

func TestDatabaseCursors(t *testing.T) {
	h := newDBHost(t, "big")
	c := openConn(t, h, map[string]any{"main": "big"})
	h.mustCall(t, "db.exec", map[string]any{"conn": c, "sql": `CREATE TABLE n(i INTEGER, pad TEXT);
		WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 12345) INSERT INTO n SELECT i, 'x' FROM s`})
	// Untyped queries keep the row cap.
	if _, err := h.tryCall("db.query", map[string]any{"conn": c, "sql": "SELECT i FROM n"}); err == nil || !strings.Contains(err.Message, "more than") {
		t.Fatalf("untyped cap: %v", err)
	}
	var page typedPage
	if err := json.Unmarshal(h.mustCall(t, "db.query", map[string]any{"conn": c, "sql": "SELECT i FROM n ORDER BY i", "typed": true}), &page); err != nil {
		t.Fatal(err)
	}
	total, pages, last := len(page.Rows), 1, 0
	cursor := page.Cursor
	if len(page.Rows) != defaultPageRows || cursor == 0 {
		t.Fatalf("first page %d rows cursor %d", len(page.Rows), cursor)
	}
	// A second statement on the same connection while the cursor is open
	// works, as with database/sql + modernc on one connection.
	h.mustCall(t, "db.exec", map[string]any{"conn": c, "sql": "CREATE TABLE side(x); INSERT INTO side VALUES (1)"})
	h.mustCall(t, "db.query", map[string]any{"conn": c, "sql": "SELECT count(*) FROM n", "typed": true})
	for cursor != 0 {
		var next typedPage
		if err := json.Unmarshal(h.mustCall(t, "db.next", map[string]any{"cursor": cursor}), &next); err != nil {
			t.Fatal(err)
		}
		for _, row := range next.Rows {
			var i int
			_ = json.Unmarshal(row[0], &i)
			if i <= last {
				t.Fatalf("out of order %d after %d", i, last)
			}
			last = i
		}
		total += len(next.Rows)
		pages++
		cursor = next.Cursor
	}
	if total != 12345 || pages != 13 || last != 12345 {
		t.Fatalf("total %d pages %d last %d", total, pages, last)
	}
	if len(h.dbs.cursors) != 0 {
		t.Fatal("finished cursor left open")
	}
	// pageRows and the byte cap bound a page.
	_ = json.Unmarshal(h.mustCall(t, "db.query", map[string]any{"conn": c, "sql": "SELECT i FROM n", "typed": true, "pageRows": 10000}), &page)
	if len(page.Rows) != 10000 || page.Cursor == 0 {
		t.Fatal(len(page.Rows))
	}
	h.mustCall(t, "db.closeCursor", map[string]any{"cursor": page.Cursor})
	h.mustCall(t, "db.closeCursor", map[string]any{"cursor": page.Cursor})
	if _, err := h.tryCall("db.next", map[string]any{"cursor": page.Cursor}); err == nil || err.Code != "BadCursor" {
		t.Fatalf("closed cursor: %v", err)
	}
	_ = json.Unmarshal(h.mustCall(t, "db.query", map[string]any{"conn": c, "sql": "SELECT zeroblob(1000000) FROM n LIMIT 10", "typed": true, "pageRows": 10}), &page)
	if len(page.Rows) != 4 || page.Cursor == 0 {
		t.Fatalf("byte cap: %d rows", len(page.Rows))
	}
	for _, bad := range []int{-1, maxPageRows + 1} {
		if _, err := h.tryCall("db.query", map[string]any{"conn": c, "sql": "SELECT 1", "typed": true, "pageRows": bad}); err == nil {
			t.Fatal(bad)
		}
	}
	// Cursors close with their connection.
	_ = json.Unmarshal(h.mustCall(t, "db.query", map[string]any{"conn": c, "sql": "SELECT i FROM n", "typed": true}), &page)
	h.mustCall(t, "db.close", map[string]any{"conn": c})
	if _, err := h.tryCall("db.next", map[string]any{"cursor": page.Cursor}); err == nil || len(h.dbs.cursors) != 0 {
		t.Fatalf("cursor outlived its connection: %v", err)
	}
}

// TestNativeSecondStatementWhileReading documents the native behaviour the
// cursor test matches: one modernc connection runs other statements while
// rows are open.
func TestNativeSecondStatementWhileReading(t *testing.T) {
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(t.TempDir(), "n.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	conn, _ := db.Conn(ctx)
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "CREATE TABLE n(i); INSERT INTO n VALUES (1),(2),(3)"); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.QueryContext(ctx, "SELECT i FROM n")
	if err != nil {
		t.Fatal(err)
	}
	rows.Next()
	if _, err := conn.ExecContext(ctx, "CREATE TABLE side(x); INSERT INTO side VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM n").Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	count := 1
	for rows.Next() {
		count++
	}
	if rows.Err() != nil || count != 3 {
		t.Fatal(count, rows.Err())
	}
}

func TestDatabaseConcurrentHostGoroutines(t *testing.T) {
	h := newDBHost(t, "a")
	c := openConn(t, h, map[string]any{"main": "a"})
	h.mustCall(t, "db.exec", map[string]any{"conn": c, "sql": "CREATE TABLE t(x)"})
	h.mustCall(t, "db.exec", map[string]any{"sql": "CREATE TABLE t(x)"})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				h.mustCall(t, "db.exec", map[string]any{"conn": c, "sql": "INSERT INTO t VALUES (?)", "params": []any{i}})
				h.mustCall(t, "db.exec", map[string]any{"sql": "INSERT INTO t VALUES (?)", "params": []any{i}})
				raw := h.mustCall(t, "db.query", map[string]any{"conn": c, "sql": "SELECT x FROM t", "typed": true, "pageRows": 7})
				var page typedPage
				_ = json.Unmarshal(raw, &page)
				if page.Cursor != 0 {
					h.mustCall(t, "db.next", map[string]any{"cursor": page.Cursor})
					h.mustCall(t, "db.closeCursor", map[string]any{"cursor": page.Cursor})
				}
				h.mustCall(t, "db.query", map[string]any{"sql": "SELECT count(*) FROM t"})
			}
		}()
	}
	wg.Wait()
	raw := h.mustCall(t, "db.query", map[string]any{"conn": c, "sql": "SELECT count(*) FROM t", "typed": true})
	if !strings.Contains(string(raw), `[[400]]`) {
		t.Fatal(string(raw))
	}
}

func TestSnapshotIncludesNamedDatabases(t *testing.T) {
	data := t.TempDir()
	if err := os.MkdirAll(filepath.Join(data, "databases"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"db.sqlite", "databases/catalog.sqlite", "databases/Bad.sqlite", "databases/x.sqlite-wal"} {
		_ = os.WriteFile(filepath.Join(data, filepath.FromSlash(name)), nil, 0o600)
	}
	files := sqliteFiles(data)
	if strings.Join(files, ",") != "db.sqlite,databases/catalog.sqlite" {
		t.Fatal(files)
	}
	if !snapshotPath("databases/catalog.sqlite") || snapshotPath("databases/catalog.sqlite-wal") || snapshotPath("databases/../db.sqlite") || snapshotPath("databases/Bad.sqlite") {
		t.Fatal("snapshotPath")
	}
}

func TestBackupRestoreNamedDatabases(t *testing.T) {
	manifest := notesManifest()
	store := manifest["server"].(map[string]any)["permissions"].([]any)[0].(map[string]any)
	store["databases"] = []any{"catalog"}
	d := newFakeDyner(t, manifest, notesSource)
	m := newTestManager(t, d, t.TempDir(), nil)
	if _, err := m.Install(context.Background(), exampleStore); err != nil {
		t.Fatal(err)
	}
	s, _ := m.get(exampleStore)
	h := s.currentHost()
	c := openConn(t, h, map[string]any{"main": "catalog"})
	h.mustCall(t, "db.exec", map[string]any{"conn": c, "sql": "CREATE TABLE photos(path TEXT); INSERT INTO photos VALUES ('kept.jpg')"})
	backup, err := m.Backup(exampleStore)
	if err != nil {
		t.Fatal(err)
	}
	// Backup restarted the runtime: the old handle is gone.
	h = s.currentHost()
	if _, err := h.tryCall("db.query", map[string]any{"conn": c, "sql": "SELECT 1"}); err == nil {
		t.Fatal("handle survived a restart")
	}
	c = openConn(t, h, map[string]any{"main": "catalog"})
	h.mustCall(t, "db.exec", map[string]any{"conn": c, "sql": "DELETE FROM photos"})
	if _, err := m.Restore(exampleStore, backup.ID); err != nil {
		t.Fatal(err)
	}
	h = s.currentHost()
	c = openConn(t, h, map[string]any{"main": "catalog"})
	raw := h.mustCall(t, "db.query", map[string]any{"conn": c, "sql": "SELECT path FROM photos", "typed": true})
	if !strings.Contains(string(raw), `[["kept.jpg"]]`) {
		t.Fatalf("restored %s", raw)
	}
}

// TestDatabaseReadOnlyHandles: a read-only handle opens its files with
// SQLite's read-only flag, so SQL cannot write them even after turning
// query_only off; it reads a WAL database while a writer has it open,
// and opening it changes nothing on disk.
func TestDatabaseReadOnlyHandles(t *testing.T) {
	h := newDBHost(t, "catalog", "curation", "fresh")
	writer := openConn(t, h, map[string]any{"main": "catalog", "attach": []string{"curation"}})
	h.mustCall(t, "db.exec", map[string]any{"conn": writer, "sql": "CREATE TABLE photos(path TEXT); CREATE TABLE curation.likes(n); INSERT INTO photos VALUES ('a')"})

	ro := openConn(t, h, map[string]any{"main": "catalog", "attach": []string{"curation"}, "readOnly": true})
	for _, file := range []string{"catalog.sqlite-shm", "catalog.sqlite-wal"} {
		if _, err := os.Stat(filepath.Join(h.dataDir, "databases", file)); err != nil {
			t.Fatalf("the writer's WAL files: %v", err)
		}
	}
	h.mustCall(t, "db.exec", map[string]any{"conn": ro, "sql": "PRAGMA query_only=OFF"})
	for _, statement := range []string{"INSERT INTO photos VALUES ('x')", "INSERT INTO curation.likes VALUES (1)", "CREATE TABLE more(x)",
		"PRAGMA journal_mode=DELETE", "PRAGMA curation.user_version=7"} {
		_, err := h.tryCall("db.exec", map[string]any{"conn": ro, "sql": statement})
		if statement == "PRAGMA journal_mode=DELETE" {
			// Reports the mode it could not change.
			continue
		}
		if err == nil || !strings.Contains(strings.ToLower(err.Message), "readonly") {
			t.Fatalf("%s on a read-only handle: %v", statement, err)
		}
	}
	// The reader sees the writer's committed rows, WAL included.
	h.mustCall(t, "db.exec", map[string]any{"conn": writer, "sql": "INSERT INTO photos VALUES ('b')"})
	var page typedPage
	if err := json.Unmarshal(h.mustCall(t, "db.query", map[string]any{"conn": ro, "typed": true, "sql": "SELECT count(*) FROM photos"}), &page); err != nil ||
		len(page.Rows) != 1 || string(page.Rows[0][0]) != "2" {
		t.Fatalf("reader: %+v %v", page, err)
	}
	var mode string
	_ = json.Unmarshal(h.mustCall(t, "db.query", map[string]any{"conn": writer, "typed": true, "sql": "PRAGMA journal_mode"}), &page)
	if mode = string(page.Rows[0][0]); mode != `"wal"` {
		t.Fatalf("journal mode %s", mode)
	}
	h.mustCall(t, "db.close", map[string]any{"conn": ro})
	h.mustCall(t, "db.close", map[string]any{"conn": writer})

	// With no writer open (no -shm), and for a database nobody wrote yet.
	if _, err := os.Stat(filepath.Join(h.dataDir, "databases", "catalog.sqlite-shm")); err == nil {
		t.Fatal("the -shm outlived the last connection")
	}
	ro = openConn(t, h, map[string]any{"main": "catalog", "readOnly": true})
	if err := json.Unmarshal(h.mustCall(t, "db.query", map[string]any{"conn": ro, "typed": true, "sql": "SELECT count(*) FROM photos"}), &page); err != nil ||
		string(page.Rows[0][0]) != "2" {
		t.Fatalf("reader without a writer: %+v %v", page, err)
	}
	fresh := openConn(t, h, map[string]any{"main": "fresh", "readOnly": true})
	if _, err := h.tryCall("db.exec", map[string]any{"conn": fresh, "sql": "PRAGMA query_only=OFF; CREATE TABLE x(y)"}); err == nil {
		t.Fatal("wrote a fresh database through a read-only handle")
	}
}
