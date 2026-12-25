package hosted

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"database/sql"
	"path/filepath"
)

// goCaller runs SQL functions in Go, standing in for a service guest.
type goCaller struct {
	calls  atomic.Int64
	framed atomic.Int64
	fn     func(name string, args []any) (any, error)
}

func (c *goCaller) callSQLFunction(input []byte) (json.RawMessage, error) {
	c.calls.Add(1)
	var call struct {
		Name string
		Args []any
	}
	decoder := json.NewDecoder(strings.NewReader(string(input)))
	decoder.UseNumber()
	if err := decoder.Decode(&call); err != nil {
		return nil, err
	}
	for i, arg := range call.Args {
		value, err := sqlValue(arg)
		if err != nil {
			return nil, err
		}
		call.Args[i] = value
	}
	result, err := c.fn(call.Name, call.Args)
	if err != nil {
		return nil, err
	}
	return appendTypedValue(nil, result), nil
}

// callSQLFunctionFrame decodes a frame (db_functions_frame.go) and
// encodes the reply independently of the host's own codec.
func (c *goCaller) callSQLFunctionFrame(frame []byte) ([]byte, error) {
	c.calls.Add(1)
	c.framed.Add(1)
	b := frame[frameHeaderSize:] // the header is the runtime's to fill
	name := string(b[1 : 1+b[0]])
	b = b[1+b[0]:]
	args := make([]any, b[0])
	b = b[1:]
	for i := range args {
		tag := b[0]
		b = b[1:]
		switch tag {
		case 1:
			args[i] = int64(binary.LittleEndian.Uint64(b))
			b = b[8:]
		case 2:
			args[i] = math.Float64frombits(binary.LittleEndian.Uint64(b))
			b = b[8:]
		case 3, 4:
			n := binary.LittleEndian.Uint32(b)
			data := append([]byte{}, b[4:4+n]...)
			b = b[4+n:]
			if tag == 3 {
				args[i] = string(data)
			} else {
				args[i] = data
			}
		}
	}
	result, err := c.fn(name, args)
	if err != nil {
		return append([]byte{1}, err.Error()...), nil
	}
	out := []byte{0}
	switch v := result.(type) {
	case nil:
		out = append(out, 0)
	case int64:
		out = binary.LittleEndian.AppendUint64(append(out, 1), uint64(v))
	case float64:
		out = binary.LittleEndian.AppendUint64(append(out, 2), math.Float64bits(v))
	case string:
		out = append(binary.LittleEndian.AppendUint32(append(out, 3), uint32(len(v))), v...)
	case []byte:
		out = append(binary.LittleEndian.AppendUint32(append(out, 4), uint32(len(v))), v...)
	default:
		return nil, fmt.Errorf("unsupported %T", result)
	}
	return out, nil
}

func reverse(s string) string {
	r := []rune(s)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}

func callWith(t testing.TB, h *hostAPI, ctx context.Context, op string, args any) (json.RawMessage, *hostError) {
	t.Helper()
	payload, _ := json.Marshal(args)
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *hostError      `json:"error"`
	}
	if err := json.Unmarshal([]byte(h.dispatch(ctx, op, string(payload))), &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope.Result, envelope.Error
}

func TestSQLFunctionsOnHandle(t *testing.T) {
	for _, wire := range []string{"", sqlFunctionWireFrames} {
		t.Run("wire="+wire, func(t *testing.T) { testSQLFunctionsOnHandle(t, wire) })
	}
}

func testSQLFunctionsOnHandle(t *testing.T, wire string) {
	h := newDBHost(t, "catalog")
	caller := &goCaller{fn: func(name string, args []any) (any, error) {
		switch name {
		case "rev_text":
			if args[0] == nil {
				return nil, nil
			}
			return reverse(args[0].(string)), nil
		case "add_all":
			var sum int64
			for _, arg := range args {
				sum += arg.(int64)
			}
			return sum, nil
		case "echo_value":
			return args[0], nil
		case "fail_always":
			return nil, errors.New("deliberate failure")
		}
		return nil, fmt.Errorf("unknown %s", name)
	}}
	ctx := withSQLFunctionCaller(context.Background(), caller)
	functions := []map[string]any{{"name": "rev_text", "nArgs": 1, "deterministic": true}, {"name": "add_all", "nArgs": -1},
		{"name": "echo_value", "nArgs": 1}, {"name": "fail_always", "nArgs": 0}}
	raw, herr := callWith(t, h, ctx, "db.open", map[string]any{"main": "catalog", "functions": functions, "functionWire": wire})
	if herr != nil {
		t.Fatal(herr)
	}
	var opened struct{ Conn int64 }
	_ = json.Unmarshal(raw, &opened)
	c := opened.Conn
	exec := func(sql string, params ...any) json.RawMessage {
		t.Helper()
		if params == nil {
			params = []any{}
		}
		raw, herr := callWith(t, h, ctx, "db.query", map[string]any{"conn": c, "sql": sql, "params": params, "typed": true})
		if herr != nil {
			t.Fatalf("%s: %v", sql, herr)
		}
		return raw
	}
	exec(`CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT, rev TEXT);
		CREATE TABLE log(rev TEXT);
		CREATE TRIGGER notes_log AFTER INSERT ON notes BEGIN INSERT INTO log VALUES (rev_text(NEW.body)); END;
		CREATE INDEX notes_rev ON notes(rev_text(body))`)
	exec(`INSERT INTO notes(id, body, rev) VALUES (1, 'abc', rev_text(?)), (2, 'héllo', NULL)
		ON CONFLICT(id) DO UPDATE SET rev = rev_text(excluded.body)`, "xyz")
	exec(`INSERT INTO notes(id, body) VALUES (1, 'again') ON CONFLICT(id) DO UPDATE SET rev = rev_text(excluded.body)`)
	if got := exec(`SELECT rev_text(body), rev FROM notes WHERE rev_text(body) = 'olléh' OR id = 1 ORDER BY id`); !strings.Contains(string(got), `"rows":[["cba","niaga"],["olléh",null]]`) {
		t.Fatal(string(got))
	}
	if got := exec(`SELECT group_concat(rev, ',') FROM log`); !strings.Contains(string(got), `[["cba,olléh"]]`) {
		t.Fatal(string(got))
	}
	if got := exec(`SELECT add_all(1, 2, 3), add_all(), echo_value(?), echo_value(?), echo_value(2.5), echo_value(NULL)`, json.RawMessage(`{"b":"AAEC"}`), "t"); !strings.Contains(string(got), `[[6,0,{"b":"AAEC"},"t",2.5,null]]`) {
		t.Fatal(string(got))
	}
	if _, herr := callWith(t, h, ctx, "db.query", map[string]any{"conn": c, "sql": "SELECT fail_always()"}); herr == nil || !strings.Contains(herr.Message, "deliberate failure") {
		t.Fatalf("guest error: %v", herr)
	}
	if _, herr := callWith(t, h, ctx, "db.query", map[string]any{"conn": c, "sql": "SELECT rev_text(1, 2)"}); herr == nil || !strings.Contains(herr.Message, "wrong number of arguments") {
		t.Fatalf("arity: %v", herr)
	}
	// Other connections do not see the functions.
	other := openConn(t, h, map[string]any{"main": "catalog"})
	if _, err := h.tryCall("db.query", map[string]any{"conn": other, "sql": "SELECT rev_text('x')"}); err == nil || !strings.Contains(err.Message, "no such function") {
		t.Fatalf("leaked: %v", err)
	}
	if _, err := h.tryCall("db.query", map[string]any{"sql": "SELECT rev_text('x')"}); err == nil {
		t.Fatal("default connection sees the function")
	}
	// A second handle declares the same name with another arity.
	raw, herr = callWith(t, h, ctx, "db.open", map[string]any{"main": "catalog", "functions": []map[string]any{{"name": "rev_text", "nArgs": 2}}})
	if herr != nil {
		t.Fatal(herr)
	}
	var second struct{ Conn int64 }
	_ = json.Unmarshal(raw, &second)
	if _, herr := callWith(t, h, ctx, "db.query", map[string]any{"conn": second.Conn, "sql": "SELECT rev_text('a')"}); herr == nil {
		t.Fatal("second handle took the first arity")
	}
	if framed := caller.framed.Load(); (wire == "") != (framed == 0) {
		t.Fatalf("wire %q: %d framed calls", wire, framed)
	}
	bindings := sqlFunctionBindingCount()
	h.mustCall(t, "db.close", map[string]any{"conn": second.Conn})
	if sqlFunctionBindingCount() != bindings-1 {
		t.Fatal("close kept the binding")
	}
	h.resetDatabases()
	if sqlFunctionBindingCount() != bindings-5 {
		t.Fatalf("restart kept bindings: %d", sqlFunctionBindingCount())
	}
}

func TestSQLFunctionDeclarationsRefused(t *testing.T) {
	h := newDBHost(t, "catalog")
	ctx := withSQLFunctionCaller(context.Background(), &goCaller{fn: func(string, []any) (any, error) { return nil, nil }})
	for _, fn := range []map[string]any{
		{"name": "lower", "nArgs": 1}, {"name": "json_extract", "nArgs": -1}, {"name": "printf", "nArgs": 2},
		{"name": "ab", "nArgs": 1}, {"name": "Upper_x", "nArgs": 1}, {"name": "bad-name", "nArgs": 1}, {"name": "okay_name", "nArgs": 200},
	} {
		if _, herr := callWith(t, h, ctx, "db.open", map[string]any{"main": "catalog", "functions": []any{fn}}); herr == nil {
			t.Fatalf("accepted %v", fn)
		}
	}
	many := []any{}
	for i := 0; i < maxSQLFunctions+1; i++ {
		many = append(many, map[string]any{"name": fmt.Sprintf("fn_%d", i), "nArgs": 1})
	}
	if _, herr := callWith(t, h, ctx, "db.open", map[string]any{"functions": []any{map[string]any{"name": "fine_name", "nArgs": 1}}, "functionWire": "frames9"}); herr == nil || !strings.Contains(herr.Message, "frames1") {
		t.Fatalf("unknown wire: %v", herr)
	}
	if _, herr := callWith(t, h, ctx, "db.open", map[string]any{"functions": many}); herr == nil {
		t.Fatal("33 functions")
	}
	if _, herr := callWith(t, h, ctx, "db.open", map[string]any{"functions": []any{map[string]any{"name": "dup_name", "nArgs": 1}, map[string]any{"name": "dup_name", "nArgs": 2}}}); herr == nil {
		t.Fatal("duplicate")
	}
	// Classic (per-call) mode: no service runtime to call back into.
	if _, herr := callWith(t, h, context.Background(), "db.open", map[string]any{"functions": []any{map[string]any{"name": "fine_name", "nArgs": 1}}}); herr == nil || herr.Code != "Unavailable" || !strings.Contains(herr.Message, "service mode") {
		t.Fatalf("classic: %v", herr)
	}
	if len(h.namedHandles()) != 0 || h.dbs.open != 0 {
		t.Fatal("a refused open left a handle")
	}
}

// TestSQLiteConnLayout fails when modernc.org/sqlite changes the
// connection fields db_functions.go reads.
func TestSQLiteConnLayout(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "x.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Raw(func(driverConn any) error {
		_, handle, err := sqliteConnHandles(driverConn)
		if err == nil && handle == 0 {
			err = errors.New("nil sqlite3*")
		}
		return err
	}); err != nil {
		t.Fatalf("modernc.org/sqlite layout check: %v", err)
	}
}

func TestSQLFunctionsConcurrent(t *testing.T) {
	h := newDBHost(t, "catalog")
	caller := &goCaller{fn: func(name string, args []any) (any, error) { return args[0].(int64) * 2, nil }}
	ctx := withSQLFunctionCaller(context.Background(), caller)
	// Handles open one at a time (concurrent opens of one file can meet
	// SQLITE_BUSY while setting the journal mode) and then run together.
	conns := make([]int64, 6)
	for i := range conns {
		raw, herr := callWith(t, h, ctx, "db.open", map[string]any{"main": "catalog", "functions": []any{map[string]any{"name": "twice", "nArgs": 1, "deterministic": true}}})
		if herr != nil {
			t.Fatal(herr)
		}
		var opened struct{ Conn int64 }
		_ = json.Unmarshal(raw, &opened)
		conns[i] = opened.Conn
	}
	var wg sync.WaitGroup
	for _, conn := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			opened := struct{ Conn int64 }{conn}
			for i := 0; i < 20; i++ {
				raw, herr := callWith(t, h, ctx, "db.query", map[string]any{"conn": opened.Conn, "typed": true,
					"sql": "WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 50) SELECT sum(twice(i)) FROM s"})
				if herr != nil || !strings.Contains(string(raw), "[[2550]]") {
					t.Error(string(raw), herr)
					return
				}
			}
		}()
	}
	wg.Wait()
	if caller.calls.Load() != 6*20*50 {
		t.Fatal(caller.calls.Load())
	}
}

// BenchmarkSQLFunctionNativeSelect1000 measures the host side of a
// guest-defined function without Wasm: SQLite → trampoline → JSON →
// caller → JSON → result, once per row of a 1000-row SELECT.
func BenchmarkSQLFunctionNativeSelect1000(b *testing.B) {
	h := newDBHost(b, "catalog")
	caller := &goCaller{fn: func(name string, args []any) (any, error) { return args[0], nil }}
	ctx := withSQLFunctionCaller(context.Background(), caller)
	raw, herr := callWith(b, h, ctx, "db.open", map[string]any{"main": "catalog", "functions": []any{map[string]any{"name": "same_value", "nArgs": 1, "deterministic": true}}})
	if herr != nil {
		b.Fatal(herr)
	}
	var opened struct{ Conn int64 }
	_ = json.Unmarshal(raw, &opened)
	for _, variant := range []struct{ name, sql string }{
		{"plain", "WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 1000) SELECT sum(i) FROM s"},
		{"function", "WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 1000) SELECT sum(same_value(i)) FROM s"},
	} {
		b.Run(variant.name, func(b *testing.B) {
			for b.Loop() {
				if _, herr := callWith(b, h, ctx, "db.query", map[string]any{"conn": opened.Conn, "sql": variant.sql}); herr != nil {
					b.Fatal(herr)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N)/1000, "µs/row")
		})
	}
}
