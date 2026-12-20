//go:build dbv2sqldriver

// These tests run the Go SDK's database/sql driver natively against a real
// hostAPI. The wasmserver module is separate from this one, so they need a
// workspace; TestSQLDriverNativeHarness (db_v2_harness_test.go) runs them:
//
//	GOWORK=<go.work using . and ./wasmserver> go test -tags dbv2sqldriver ./shellagent/hosted -run SQLDriver -bench SQLDriver

package hosted

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/amitbet/dynapp-agent/wasmserver"
	"github.com/amitbet/dynapp-agent/wasmserver/sqldriver"
)

func wireTestHost(tb testing.TB, h *hostAPI) {
	ctx := context.Background()
	wasmserver.TestHost = func(op string, args []byte) []byte {
		return []byte(h.dispatch(ctx, op, string(args)))
	}
	tb.Cleanup(func() { wasmserver.TestHost = nil })
}

func TestSQLDriverAgainstHost(t *testing.T) {
	h := newDBHost(t, "catalog", "curation", "ai")
	wireTestHost(t, h)
	catalog, err := sql.Open(sqldriver.DriverName, "catalog?attach=curation&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if err := catalog.Ping(); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Exec(`CREATE TABLE photos(id INTEGER PRIMARY KEY, path TEXT, taken DATETIME, score REAL, v BLOB);
		CREATE TABLE curation.likes(photo INTEGER)`); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2024, 1, 2, 3, 4, 5, 600, time.UTC)
	result, err := catalog.Exec(`INSERT INTO photos(path, taken, score, v) VALUES (:path, :taken, :score, :v)`,
		sql.Named("path", "a.jpg"), sql.Named("taken", at), sql.Named("score", 2.0), sql.Named("v", []byte{1, 2, 3}))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	var path string
	var taken time.Time
	var score float64
	var v []byte
	if err := catalog.QueryRow(`SELECT path, taken, score, v FROM photos WHERE id = ?`, id).Scan(&path, &taken, &score, &v); err != nil {
		t.Fatal(err)
	}
	if path != "a.jpg" || !taken.Equal(at) || score != 2 || string(v) != "\x01\x02\x03" {
		t.Fatal(path, taken, score, v)
	}
	// A typed REAL stays REAL even when integral.
	var kind string
	if err := catalog.QueryRow(`SELECT typeof(score) FROM photos`).Scan(&kind); err != nil || kind != "real" {
		t.Fatal(kind, err)
	}

	// Transactions on one handle; a read-only transaction refuses writes.
	tx, _ := catalog.Begin()
	if _, err := tx.Exec(`INSERT INTO curation.likes VALUES (?)`, id); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(`SELECT photo FROM curation.likes`)
	if err != nil {
		t.Fatal(err)
	}
	// A statement while rows are open on the same connection.
	if _, err := tx.Exec(`INSERT INTO curation.likes VALUES (99)`); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	ro, _ := catalog.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if _, err := ro.Exec(`DELETE FROM photos`); err == nil {
		t.Fatal("read-only transaction wrote")
	}
	_ = ro.Rollback()
	if _, err := catalog.Exec(`INSERT INTO curation.likes VALUES (1)`); err != nil {
		t.Fatal("query_only outlived the read-only transaction:", err)
	}
	var likes int
	if err := catalog.QueryRow(`SELECT count(*) FROM curation.likes`).Scan(&likes); err != nil || likes != 1 {
		t.Fatal(likes, err)
	}

	// Errors keep their code.
	var coded *wasmserver.Error
	if _, err := catalog.Exec(`ATTACH DATABASE 'x.sqlite' AS x`); !errors.As(err, &coded) || coded.Code != "SQLiteError" {
		t.Fatal(err)
	}
	if _, err := sql.Open(sqldriver.DriverName, "nope"); err != nil {
		t.Fatal(err)
	}
	undeclared, _ := sql.Open(sqldriver.DriverName, "nope")
	if err := undeclared.Ping(); !errors.As(err, &coded) || coded.Code != "PermissionDenied" {
		t.Fatal(err)
	}

	// A handle the host forgot (runtime restart) is replaced transparently.
	h.resetDatabases()
	if err := catalog.QueryRow(`SELECT count(*) FROM photos`).Scan(&likes); err != nil || likes != 1 {
		t.Fatal(likes, err)
	}

	// Large scans page through cursors.
	if _, err := catalog.Exec(`WITH RECURSIVE s(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM s WHERE i < 25000) INSERT INTO photos(id, path) SELECT i, 'p' || i FROM s`); err != nil {
		t.Fatal(err)
	}
	rows, err = catalog.Query(`SELECT id, path FROM photos ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			t.Fatal(err)
		}
		n++
		if id != int64(n) {
			t.Fatal(id, n)
		}
	}
	if rows.Err() != nil || n != 25000 {
		t.Fatal(n, rows.Err())
	}
	if len(h.dbs.cursors) != 0 {
		t.Fatal("cursor left open")
	}
	// Breaking out early closes the cursor.
	rows, _ = catalog.Query(`SELECT id FROM photos`)
	rows.Next()
	rows.Close()
	if len(h.dbs.cursors) != 0 {
		t.Fatal("cursor left open after Close")
	}
	ctx, cancel := context.WithCancel(context.Background())
	rows, _ = catalog.QueryContext(ctx, `SELECT id FROM photos`)
	rows.Next()
	cancel()
	for rows.Next() {
	}
	if !errors.Is(rows.Err(), context.Canceled) && !strings.Contains(rows.Err().Error(), "canceled") {
		t.Fatal(rows.Err())
	}
	rows.Close()
	if len(h.dbs.cursors) != 0 {
		t.Fatal("cursor left open after cancel")
	}
}

func benchDriverDB(b *testing.B) *sql.DB {
	h, _ := benchHost(b)
	wireTestHost(b, h)
	db, err := sql.Open(sqldriver.DriverName, "bench")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	return db
}

// BenchmarkSQLDriverQueryOneRow: database/sql + sqldriver + JSON + hostAPI
// for one row, natively (no Wasm).
func BenchmarkSQLDriverQueryOneRow(b *testing.B) {
	db := benchDriverDB(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var id int64
		var path string
		var taken any
		var score float64
		var v []byte
		if err := db.QueryRow("SELECT id, path, taken, score, v FROM photos WHERE id = ?", 42).Scan(&id, &path, &taken, &score, &v); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSQLDriverScan: a 10k-row scan through sqldriver cursors.
func BenchmarkSQLDriverScan(b *testing.B) {
	db := benchDriverDB(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.Query("SELECT id, path, taken, score, v FROM photos")
		if err != nil {
			b.Fatal(err)
		}
		n := 0
		for rows.Next() {
			var id int64
			var path string
			var taken any
			var score float64
			var v []byte
			_ = rows.Scan(&id, &path, &taken, &score, &v)
			n++
		}
		rows.Close()
		if n != benchRows {
			b.Fatal(n)
		}
	}
}
