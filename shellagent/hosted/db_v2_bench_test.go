package hosted

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
)

const benchRows = 10000

const benchSchema = `CREATE TABLE photos(id INTEGER PRIMARY KEY, path TEXT NOT NULL, taken DATETIME, score REAL, v BLOB);
	WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 10000)
	INSERT INTO photos SELECT i, printf('photos/%05d.jpg', i), '2024-01-02 03:04:05', i / 4.0, randomblob(64) FROM s`

func benchHost(b *testing.B) (*hostAPI, int64) {
	h := newDBHost(b, "bench")
	c := openConn(b, h, map[string]any{"main": "bench"})
	h.mustCall(b, "db.exec", map[string]any{"conn": c, "sql": benchSchema})
	return h, c
}

// BenchmarkHostQueryTypedOneRow is the per-call overhead of a typed
// db.query returning one row through hostAPI.dispatch (JSON in and out).
func BenchmarkHostQueryTypedOneRow(b *testing.B) {
	h, c := benchHost(b)
	payload, _ := json.Marshal(map[string]any{"conn": c, "sql": "SELECT id, path, taken, score, v FROM photos WHERE id = ?", "params": []any{42}, "typed": true})
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.dispatch(ctx, "db.query", string(payload))
	}
}

// BenchmarkHostQueryTypedOneRowCallCtx is the same with a cancellable
// call context, as the sandboxes pass.
func BenchmarkHostQueryTypedOneRowCallCtx(b *testing.B) {
	h, c := benchHost(b)
	payload, _ := json.Marshal(map[string]any{"conn": c, "sql": "SELECT id, path, taken, score, v FROM photos WHERE id = ?", "params": []any{42}, "typed": true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.dispatch(ctx, "db.query", string(payload))
	}
}

// BenchmarkHostCursorScan reads 10k rows through db.query + db.next.
func BenchmarkHostCursorScan(b *testing.B) {
	h, c := benchHost(b)
	payload, _ := json.Marshal(map[string]any{"conn": c, "sql": "SELECT id, path, taken, score, v FROM photos", "typed": true})
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reply := h.dispatch(ctx, "db.query", string(payload))
		for {
			var page struct {
				Result struct {
					Cursor int64 `json:"cursor"`
				} `json:"result"`
			}
			// Only the cursor matters here; the guest decodes the rows.
			tail := reply[max(0, len(reply)-40):]
			if i := len(tail) - 1; i > 0 {
				_ = json.Unmarshal([]byte(`{"result":{`+tail[lastIndex(tail, `"cursor"`):]), &page)
			}
			if page.Result.Cursor == 0 {
				break
			}
			next, _ := json.Marshal(map[string]any{"cursor": page.Result.Cursor})
			reply = h.dispatch(ctx, "db.next", string(next))
		}
	}
}

func lastIndex(s, sub string) int {
	for i := len(s) - len(sub); i >= 0; i-- {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return len(s)
}

func nativeDB(b *testing.B) *sql.DB {
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(b.TempDir(), "native.sqlite")))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	if _, err := db.Exec(benchSchema); err != nil {
		b.Fatal(err)
	}
	return db
}

// BenchmarkNativeQueryOneRow is the same query through database/sql +
// modernc directly.
func BenchmarkNativeQueryOneRow(b *testing.B) {
	db := nativeDB(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.Query("SELECT id, path, taken, score, v FROM photos WHERE id = ?", 42)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
			var id int64
			var path string
			var taken any
			var score float64
			var v []byte
			_ = rows.Scan(&id, &path, &taken, &score, &v)
		}
		rows.Close()
	}
}

// BenchmarkNativeQueryOneRowCtx passes a cancellable context, as an
// http.Handler using r.Context() would.
func BenchmarkNativeQueryOneRowCtx(b *testing.B) {
	db := nativeDB(b)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.QueryContext(ctx, "SELECT id, path, taken, score, v FROM photos WHERE id = ?", 42)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
			var id int64
			var path string
			var taken any
			var score float64
			var v []byte
			_ = rows.Scan(&id, &path, &taken, &score, &v)
		}
		rows.Close()
	}
}

// BenchmarkNativeScan scans 10k rows through database/sql + modernc.
func BenchmarkNativeScan(b *testing.B) {
	db := nativeDB(b)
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
