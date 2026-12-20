package sqldriver

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/amitbet/dynapp-agent/wasmserver"
)

// fakeHost answers db.* with canned replies and records each call.
type fakeHost struct {
	calls []string
	pages map[int64][]string // cursor -> remaining db.next replies
	query string             // reply to db.query
}

func (f *fakeHost) install(t *testing.T) {
	wasmserver.TestHost = func(op string, args []byte) []byte {
		f.calls = append(f.calls, op+" "+string(args))
		switch op {
		case "db.open":
			return []byte(`{"result":{"conn":7}}`)
		case "db.close", "db.closeCursor":
			return []byte(`{"result":null}`)
		case "db.exec":
			if bytes.Contains(args, []byte("lost")) {
				return []byte(`{"error":{"code":"BadConnection","message":"unknown or closed database connection"}}`)
			}
			if bytes.Contains(args, []byte("broken")) {
				return []byte(`{"error":{"code":"SQLiteError","message":"near \"broken\": syntax error"}}`)
			}
			return []byte(`{"result":{"changes":2,"lastInsertRowid":9}}`)
		case "db.query":
			return []byte(`{"result":` + f.query + `}`)
		case "db.next":
			var args2 struct{ Cursor int64 }
			_ = json.Unmarshal(args, &args2)
			list := f.pages[args2.Cursor]
			if len(list) == 0 {
				return []byte(`{"error":{"code":"BadCursor","message":"gone"}}`)
			}
			f.pages[args2.Cursor] = list[1:]
			return []byte(`{"result":` + list[0] + `}`)
		}
		return []byte(`{"error":{"code":"Unknown","message":"` + op + `"}}`)
	}
	t.Cleanup(func() { wasmserver.TestHost = nil })
}

func TestConnectorDSN(t *testing.T) {
	c, err := NewConnector("catalog?attach=curation,main&mode=ro&_pragma=busy_timeout(1000)&_txlock=immediate&pageRows=500")
	if err != nil {
		t.Fatal(err)
	}
	if c.main != "catalog" || strings.Join(c.attach, ",") != "curation,main" || !c.readOnly || c.begin != "BEGIN IMMEDIATE" || c.pageRows != 500 ||
		len(c.pragmas) != 1 || c.pragmas[0] != "PRAGMA busy_timeout=1000" {
		t.Fatalf("%+v", c)
	}
	if c, err := NewConnector("main?_pragma=query_only(1)"); err != nil || !c.readOnly {
		t.Fatal(c, err)
	}
	for _, bad := range []string{"", "Main", "file:x.db", "main?mode=rx", "main?_pragma=x;drop", "main?nope=1", "main?pageRows=0", "main?_txlock=later"} {
		if _, err := NewConnector(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestDriverRoundTrip(t *testing.T) {
	f := &fakeHost{pages: map[int64][]string{
		3: {`{"rows":[[3,null,"x",{"b":""},{"t":"2024-01-02T03:04:05Z"}]],"cursor":3}`, `{"rows":[[4,-1e999,"y",null,null]]}`},
	}}
	f.query = `{"columns":["i","f","s","b","t"],"types":["INTEGER","REAL","TEXT","BLOB","DATETIME"],"rows":[` +
		`[1,2.5,"a\"b\u00e9\n",{"b":"AAH/"},{"t":"2024-05-06T07:08:09.5Z"}],[9007199254740993,1e+21,"",null,null]],"cursor":3}`
	f.install(t)
	db, err := sql.Open(DriverName, "catalog?attach=curation&mode=ro&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := time.Date(2024, 5, 6, 7, 8, 9, 0, time.FixedZone("x", 3600))
	result, err := db.Exec("INSERT INTO t VALUES (?,?,?,?,?,?,?,?)", 1, 2.0, "s\"", []byte{0, 1}, at, nil, true, int32(5))
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := result.RowsAffected(); n != 2 {
		t.Fatal(n)
	}
	if id, _ := result.LastInsertId(); id != 9 {
		t.Fatal(id)
	}
	if !strings.Contains(f.calls[0], `db.open {"attach":["curation"],"main":"catalog","readOnly":true}`) ||
		!strings.Contains(f.calls[1], `"sql":"PRAGMA foreign_keys=1"`) ||
		!strings.Contains(f.calls[2], `"params":[1,2.0,"s\"",{"b":"AAE="},{"t":"2024-05-06T07:08:09+01:00"},null,true,5]`) {
		t.Fatalf("%q", f.calls)
	}
	if _, err := db.Exec("UPDATE t SET a = :a", sql.Named("a", 1)); err != nil || !strings.Contains(f.calls[len(f.calls)-1], `"params":{"a":1}`) {
		t.Fatal(err, f.calls[len(f.calls)-1])
	}
	if _, err := db.Exec("x", sql.Named("a", 1), 2); err == nil {
		t.Fatal("mixed parameters")
	}
	var coded *wasmserver.Error
	if _, err := db.Exec("broken"); !errors.As(err, &coded) || coded.Code != "SQLiteError" {
		t.Fatal(err)
	}

	rows, err := db.Query("SELECT i, f, s, b, t FROM t")
	if err != nil {
		t.Fatal(err)
	}
	types, _ := rows.ColumnTypes()
	if types[3].DatabaseTypeName() != "BLOB" {
		t.Fatal(types[3].DatabaseTypeName())
	}
	var got [][]any
	for rows.Next() {
		values := make([]any, 5)
		pointers := make([]any, 5)
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatal(err)
		}
		got = append(got, values)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatal(got)
	}
	first := got[0]
	if first[0] != int64(1) || first[1] != 2.5 || first[2] != "a\"b\u00e9\n" || !bytes.Equal(first[3].([]byte), []byte{0, 1, 255}) ||
		!first[4].(time.Time).Equal(time.Date(2024, 5, 6, 7, 8, 9, 5e8, time.UTC)) {
		t.Fatalf("%#v", first)
	}
	if got[1][0] != int64(9007199254740993) || got[1][1] != 1e21 || got[1][3] != nil {
		t.Fatalf("%#v", got[1])
	}
	if got[2][0] != int64(3) || got[2][1] != nil || len(got[2][3].([]byte)) != 0 || got[3][0] != int64(4) || !math.IsInf(got[3][1].(float64), -1) {
		t.Fatalf("%#v %#v", got[2], got[3])
	}

	// Closing early closes the cursor on the host.
	f.pages[3] = []string{`{"rows":[]}`}
	rows, _ = db.Query("SELECT i, f, s, b, t FROM t")
	rows.Next()
	rows.Close()
	if last := f.calls[len(f.calls)-1]; last != `db.closeCursor {"cursor":3}` {
		t.Fatal(last)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := db.QueryContext(ctx, "SELECT 1"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestDriverTransactions(t *testing.T) {
	f := &fakeHost{query: `{"columns":[],"types":[],"rows":[]}`}
	f.install(t)
	db, _ := sql.Open(DriverName, "main?_txlock=immediate")
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	_ = tx.Rollback()
	var sqls []string
	for _, call := range f.calls {
		if strings.HasPrefix(call, "db.exec") {
			var args struct{ SQL string }
			_ = json.Unmarshal([]byte(strings.TrimPrefix(call, "db.exec ")), &args)
			sqls = append(sqls, args.SQL)
		}
	}
	if strings.Join(sqls, "|") != "BEGIN IMMEDIATE|COMMIT|BEGIN; PRAGMA query_only=ON|ROLLBACK; PRAGMA query_only=OFF" {
		t.Fatal(sqls)
	}
}

func TestDriverBadConnectionRetries(t *testing.T) {
	f := &fakeHost{}
	f.install(t)
	c, _ := NewConnector("main")
	conn, err := c.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	execer := conn.(driver.ExecerContext)
	if _, err := execer.ExecContext(context.Background(), "lost", nil); !errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
	if conn.(driver.Validator).IsValid() {
		t.Fatal("a lost handle stays valid")
	}
}

func TestDecodeRejectsMalformedPages(t *testing.T) {
	for _, page := range []string{``, `{"rows":[[1]]}`, `{"columns":["a"],"rows":[[1,2]]}`, `{"columns":["a"],"rows":[[{"x":"1"}]]}`, `{"columns":["a"],"rows":[["a]]}`} {
		r := &rows{}
		if err := r.decode([]byte(page), true); err == nil {
			t.Fatalf("accepted %s", page)
		}
	}
	r := &rows{}
	if err := r.decode([]byte(` { "extra" : {"a":[1,{"b":null}]}, "columns" : ["a"] , "rows" : [ [ -12 ] , [ 1.5e3 ] ] } `), true); err != nil || len(r.page) != 2 || r.page[0] != int64(-12) || r.page[1] != 1500.0 {
		t.Fatal(r.page, err)
	}
}
