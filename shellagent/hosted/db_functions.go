package hosted

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// Guest-defined SQL scalar functions (capability db.functions).
//
// db.open {…, functions: [{name, nArgs, deterministic}]} creates each
// function on that handle's connection only, with sqlite3_create_function
// called directly (modernc's RegisterFunction is process-wide and its
// FunctionContext carries no connection in v1.53, so it cannot route a
// call to the right server). Each function's user-data pointer is a
// binding id; the trampoline looks the binding up, sends the server's
// running service guest an event of kind "sqlfn" {name, args} and waits
// for the value. Other connections never see the name ("no such
// function"), different servers may use the same name with different
// arities, and closing the handle (or a runtime restart, which closes
// every handle) removes the bindings.
//
// The calling statement runs on a host goroutine (a service-mode host op),
// so blocking there is fine. The guest must not use the same connection
// from the function: the handle is busy with the statement that called it.

// CapDatabaseFunctions is the server.requires token for SQL functions.
const CapDatabaseFunctions = "db.functions"

const maxSQLFunctions = 32

var (
	sqlFunctionNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{2,63}$`)
	// sqlFunctionDeadline bounds one callback (tests shorten it).
	sqlFunctionDeadline = 30 * time.Second
	// sqlFunctionSpin is the longest a callback polls for its reply
	// before parking (and frameReply for the next frame); see
	// adaptiveSpin.
	sqlFunctionSpin = 200 * time.Microsecond
)

// sqlFunctionMinSpin is the spin after a wait that took longer than
// sqlFunctionSpin.
const sqlFunctionMinSpin = 20 * time.Microsecond

// adaptiveSpin sizes a busy-wait from the last gap it observed: twice
// that gap (between sqlFunctionMinSpin and sqlFunctionSpin) when it was
// short enough to catch by spinning, else sqlFunctionMinSpin. A run of
// fast callbacks keeps spinning; a slow function, or a statement that
// calls one rarely, stops burning the full spin on every call.
type adaptiveSpin struct{ next atomic.Int64 } // ns; 0 until observed

func (s *adaptiveSpin) budget() time.Duration {
	if n := s.next.Load(); n > 0 {
		return time.Duration(n)
	}
	return sqlFunctionSpin
}

func (s *adaptiveSpin) observe(gap time.Duration) {
	next := sqlFunctionMinSpin
	if gap <= sqlFunctionSpin {
		next = min(max(2*gap, sqlFunctionMinSpin), sqlFunctionSpin)
	}
	s.next.Store(int64(next))
}

// sqlFunctionSpec is one declared function.
type sqlFunctionSpec struct {
	Name          string `json:"name"`
	NArgs         int    `json:"nArgs"`
	Deterministic bool   `json:"deterministic"`
}

// sqlFunctionCaller delivers a callback to the guest: input is
// {"name":…,"args":[…typed values…]}, the result one typed value.
type sqlFunctionCaller interface {
	callSQLFunction(input []byte) (json.RawMessage, error)
}

type sqlFunctionCallerKey struct{}

// withSQLFunctionCaller lets native tests stand in for a service runtime.
func withSQLFunctionCaller(ctx context.Context, caller sqlFunctionCaller) context.Context {
	return context.WithValue(ctx, sqlFunctionCallerKey{}, caller)
}

func sqlFunctionCallerFrom(ctx context.Context) sqlFunctionCaller {
	if inst := serviceInstanceFrom(ctx); inst != nil {
		return inst
	}
	caller, _ := ctx.Value(sqlFunctionCallerKey{}).(sqlFunctionCaller)
	return caller
}

func validateSQLFunctions(specs []sqlFunctionSpec) error {
	if len(specs) > maxSQLFunctions {
		return invalid("at most %d SQL functions per connection", maxSQLFunctions)
	}
	seen := map[string]bool{}
	for _, spec := range specs {
		if !sqlFunctionNamePattern.MatchString(spec.Name) {
			return invalid("SQL function name %q must match %s", spec.Name, sqlFunctionNamePattern)
		}
		if seen[spec.Name] {
			return invalid("SQL function %q is declared twice", spec.Name)
		}
		seen[spec.Name] = true
		if spec.NArgs < -1 || spec.NArgs > 127 {
			return invalid("SQL function %q: nArgs must be -1 (any) to 127", spec.Name)
		}
	}
	return nil
}

func errFunctionsNeedService() error {
	return &hostError{Code: "Unavailable", Message: "SQL functions need service mode (server.service): in the per-call mode the server " +
		"is blocked inside the host call, so SQLite could not call back into it"}
}

// ---- bindings ----

type sqlFunctionBinding struct {
	name   string
	caller sqlFunctionCaller
	// frames: calls use the binary frame wire (db_functions_frame.go).
	frames bool
}

var sqlFunctionBindings struct {
	sync.RWMutex
	next uintptr
	m    map[uintptr]*sqlFunctionBinding
}

func bindSQLFunction(binding *sqlFunctionBinding) uintptr {
	sqlFunctionBindings.Lock()
	defer sqlFunctionBindings.Unlock()
	if sqlFunctionBindings.m == nil {
		sqlFunctionBindings.m = map[uintptr]*sqlFunctionBinding{}
	}
	sqlFunctionBindings.next++
	sqlFunctionBindings.m[sqlFunctionBindings.next] = binding
	return sqlFunctionBindings.next
}

func unbindSQLFunctions(ids []uintptr) {
	sqlFunctionBindings.Lock()
	defer sqlFunctionBindings.Unlock()
	for _, id := range ids {
		delete(sqlFunctionBindings.m, id)
	}
}

func sqlFunctionBindingCount() int {
	sqlFunctionBindings.RLock()
	defer sqlFunctionBindings.RUnlock()
	return len(sqlFunctionBindings.m)
}

// installSQLFunctions creates specs on hd's connection. On error the
// caller closes the handle (which unbinds what was created).
func installSQLFunctions(hd *dbHandle, caller sqlFunctionCaller, specs []sqlFunctionSpec, frames bool) error {
	ctx := context.Background()
	for _, spec := range specs {
		var known int
		if err := hd.conn.QueryRowContext(ctx, "SELECT count(*) FROM pragma_function_list WHERE name = ?", spec.Name).Scan(&known); err != nil {
			return dbError(err)
		}
		if known > 0 {
			return invalid("SQL function %q would shadow a function SQLite already provides", spec.Name)
		}
	}
	return hd.conn.Raw(func(driverConn any) error {
		tls, db, err := sqliteConnHandles(driverConn)
		if err != nil {
			return err
		}
		for _, spec := range specs {
			id := bindSQLFunction(&sqlFunctionBinding{name: spec.Name, caller: caller, frames: frames})
			hd.functions = append(hd.functions, id)
			flags := int32(sqlite3.SQLITE_UTF8)
			if spec.Deterministic {
				flags |= sqlite3.SQLITE_DETERMINISTIC
			}
			name, err := libc.CString(spec.Name)
			if err != nil {
				return err
			}
			rc := sqlite3.Xsqlite3_create_function(tls, db, name, int32(spec.NArgs), flags, id, sqlFunctionTrampolinePointer, 0, 0)
			libc.Xfree(tls, name)
			if rc != sqlite3.SQLITE_OK {
				return &hostError{Code: "SQLiteError", Message: fmt.Sprintf("creating SQL function %q failed (code %d)", spec.Name, rc)}
			}
		}
		return nil
	})
}

// ---- modernc connection internals (pinned to modernc.org/sqlite v1.53.0) ----

// sqliteConnView mirrors the first fields of modernc's unexported conn:
//
//	type conn struct { db uintptr; tls *libc.TLS; … }
//
// checkSQLiteConnLayout verifies that shape by reflection before any use,
// so a modernc upgrade that changes it fails loudly (db.open with
// functions errors, and TestSQLiteConnLayout fails) instead of corrupting
// memory.
type sqliteConnView struct {
	db  uintptr
	tls *libc.TLS
}

var sqliteConnLayout struct {
	once sync.Once
	err  error
}

func checkSQLiteConnLayout(driverConn any) error {
	sqliteConnLayout.once.Do(func() {
		t := reflect.TypeOf(driverConn)
		if t == nil || t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.Struct || t.Elem().NumField() < 2 {
			sqliteConnLayout.err = fmt.Errorf("unexpected SQLite driver connection type %T", driverConn)
			return
		}
		s := t.Elem()
		db, tls := s.Field(0), s.Field(1)
		if s.PkgPath() != "modernc.org/sqlite" || db.Name != "db" || db.Type != reflect.TypeOf(uintptr(0)) || db.Offset != 0 ||
			tls.Name != "tls" || tls.Type != reflect.TypeOf((*libc.TLS)(nil)) || tls.Offset != unsafe.Offsetof(sqliteConnView{}.tls) {
			sqliteConnLayout.err = fmt.Errorf("modernc.org/sqlite connection layout changed (%s); SQL functions need an agent update", s)
		}
	})
	return sqliteConnLayout.err
}

func sqliteConnHandles(driverConn any) (*libc.TLS, uintptr, error) {
	if err := checkSQLiteConnLayout(driverConn); err != nil {
		return nil, 0, &hostError{Code: "Unavailable", Message: err.Error()}
	}
	view := (*sqliteConnView)(reflect.ValueOf(driverConn).UnsafePointer())
	if view.db == 0 || view.tls == nil {
		return nil, 0, errBadConnection()
	}
	return view.tls, view.db, nil
}

// cPointer turns a C address into a Go pointer without the
// unsafe.Pointer(uintptr) pattern vet reports; the memory is SQLite's.
func cPointer(addr uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&addr))
}

// sqlFunctionTrampolinePointer is sqlFunctionTrampoline as a C function
// pointer (the Go func value representation modernc's own trampolines
// use).
var sqlFunctionTrampolinePointer = func() uintptr {
	f := sqlFunctionTrampoline
	return *(*uintptr)(unsafe.Pointer(&f))
}()

// sqlFunctionTrampoline is SQLite's xFunc for every guest function.
func sqlFunctionTrampoline(tls *libc.TLS, ctx uintptr, argc int32, argv uintptr) {
	id := sqlite3.Xsqlite3_user_data(tls, ctx)
	sqlFunctionBindings.RLock()
	binding := sqlFunctionBindings.m[id]
	sqlFunctionBindings.RUnlock()
	if binding == nil {
		setSQLError(tls, ctx, "this SQL function is no longer available")
		return
	}
	if binding.frames {
		callSQLFunctionFrame(tls, ctx, argc, argv, binding)
		return
	}
	input := make([]byte, 0, 64+16*int(argc))
	input = append(input, `{"name":`...)
	input = appendJSONString(input, binding.name)
	input = append(input, `,"args":[`...)
	pointerSize := unsafe.Sizeof(uintptr(0))
	for i := 0; i < int(argc); i++ {
		if i > 0 {
			input = append(input, ',')
		}
		value := *(*uintptr)(cPointer(argv + uintptr(i)*pointerSize))
		switch sqlite3.Xsqlite3_value_type(tls, value) {
		case sqlite3.SQLITE_INTEGER:
			input = strconv.AppendInt(input, sqlite3.Xsqlite3_value_int64(tls, value), 10)
		case sqlite3.SQLITE_FLOAT:
			input = appendTypedFloat(input, sqlite3.Xsqlite3_value_double(tls, value))
		case sqlite3.SQLITE_TEXT:
			p := sqlite3.Xsqlite3_value_text(tls, value)
			n := sqlite3.Xsqlite3_value_bytes(tls, value)
			text := ""
			if p != 0 && n > 0 {
				text = unsafe.String((*byte)(cPointer(p)), int(n))
			}
			input = appendJSONString(input, text)
		case sqlite3.SQLITE_BLOB:
			n := sqlite3.Xsqlite3_value_bytes(tls, value)
			p := sqlite3.Xsqlite3_value_blob(tls, value)
			var data []byte
			if p != 0 && n > 0 {
				data = unsafe.Slice((*byte)(cPointer(p)), int(n))
			}
			input = append(input, `{"b":"`...)
			input = base64.StdEncoding.AppendEncode(input, data)
			input = append(input, `"}`...)
		default:
			input = append(input, "null"...)
		}
	}
	input = append(input, "]}"...)
	raw, err := binding.caller.callSQLFunction(input)
	if err != nil {
		setSQLError(tls, ctx, binding.name+": "+err.Error())
		return
	}
	result, err := decodeSQLFunctionResult(raw)
	if err != nil {
		setSQLError(tls, ctx, binding.name+": "+err.Error())
		return
	}
	setSQLResult(tls, ctx, result)
}

// decodeSQLFunctionResult reads one typed value (null, number, string,
// bool, {"b":…}, {"t":…}).
func decodeSQLFunctionResult(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, errors.New("the function returned invalid JSON")
	}
	if _, isList := value.([]any); isList {
		return nil, errors.New("the function returned a list; return one value")
	}
	value, err := sqlValue(value)
	if err != nil {
		var he *hostError
		if errors.As(err, &he) {
			return nil, errors.New("the function returned " + he.Message)
		}
		return nil, err
	}
	return value, nil
}

// cCopy copies data into SQLite-allocated memory (freed by the caller
// with sqlite3_free). It returns 0 for empty data or when allocation
// fails.
func cCopy(tls *libc.TLS, data string) uintptr {
	if len(data) == 0 {
		return 0
	}
	p := sqlite3.Xsqlite3_malloc(tls, int32(len(data)))
	if p != 0 {
		copy(unsafe.Slice((*byte)(cPointer(p)), len(data)), data)
	}
	return p
}

func setSQLResult(tls *libc.TLS, ctx uintptr, value any) {
	switch v := value.(type) {
	case nil:
		sqlite3.Xsqlite3_result_null(tls, ctx)
	case int64:
		sqlite3.Xsqlite3_result_int64(tls, ctx, v)
	case float64:
		sqlite3.Xsqlite3_result_double(tls, ctx, v)
	case bool:
		if v {
			sqlite3.Xsqlite3_result_int64(tls, ctx, 1)
		} else {
			sqlite3.Xsqlite3_result_int64(tls, ctx, 0)
		}
	case time.Time:
		setSQLResult(tls, ctx, v.Format("2006-01-02 15:04:05.999999999-07:00"))
	case string:
		if len(v) > maxBlobBytes {
			setSQLError(tls, ctx, "the function result is too large")
			return
		}
		p := cCopy(tls, v)
		if p == 0 && len(v) > 0 {
			sqlite3.Xsqlite3_result_error_nomem(tls, ctx)
			return
		}
		if p == 0 {
			// An empty string, not NULL.
			empty := cCopy(tls, "\x00")
			sqlite3.Xsqlite3_result_text(tls, ctx, empty, 0, sqlite3.SQLITE_TRANSIENT)
			sqlite3.Xsqlite3_free(tls, empty)
			return
		}
		sqlite3.Xsqlite3_result_text(tls, ctx, p, int32(len(v)), sqlite3.SQLITE_TRANSIENT)
		sqlite3.Xsqlite3_free(tls, p)
	case []byte:
		if len(v) > maxBlobBytes {
			setSQLError(tls, ctx, "the function result is too large")
			return
		}
		if len(v) == 0 {
			sqlite3.Xsqlite3_result_zeroblob(tls, ctx, 0)
			return
		}
		p := cCopy(tls, unsafe.String(unsafe.SliceData(v), len(v)))
		if p == 0 {
			sqlite3.Xsqlite3_result_error_nomem(tls, ctx)
			return
		}
		sqlite3.Xsqlite3_result_blob(tls, ctx, p, int32(len(v)), sqlite3.SQLITE_TRANSIENT)
		sqlite3.Xsqlite3_free(tls, p)
	default:
		setSQLError(tls, ctx, fmt.Sprintf("unsupported result type %T", value))
	}
}

func setSQLError(tls *libc.TLS, ctx uintptr, message string) {
	p := cCopy(tls, message)
	sqlite3.Xsqlite3_result_error(tls, ctx, p, int32(len(message)))
	if p != 0 {
		sqlite3.Xsqlite3_free(tls, p)
	}
}

// ---- service runtime side ----

// callSQLFunction delivers an sqlfn event to this instance and waits for
// its value. It does not take an event slot: the statement that calls the
// function usually runs for a handler that holds one, and callbacks are
// already bounded by the host's worker limit.
func (inst *serviceInstance) callSQLFunction(input []byte) (json.RawMessage, error) {
	if inst.isDead() {
		return nil, inst.lostError()
	}
	inst.mu.Lock()
	inst.eventSeq++
	id := inst.eventSeq
	inst.mu.Unlock()
	message := make([]byte, 0, len(input)+48)
	message = append(message, `{"result":{"id":`...)
	message = strconv.AppendUint(message, id, 10)
	message = append(message, `,"kind":"sqlfn","input":`...)
	message = append(message, input...)
	message = append(message, "}}"...)
	reply, err := inst.awaitSQLFunction(id, message)
	if err != nil {
		return nil, err
	}
	return decodeEnvelope(reply)
}

// awaitSQLFunction enqueues one callback event and waits for its reply.
func (inst *serviceInstance) awaitSQLFunction(id uint64, message []byte) ([]byte, error) {
	ev := &serviceEvent{id: id, message: message, reply: make(chan []byte, 1)}
	if !inst.enqueue(ev) {
		return nil, inst.lostError()
	}
	// Spin briefly first: a callback usually answers within tens of
	// microseconds, and parking this goroutine costs an OS thread wakeup
	// of about the same size on the way back.
	start := time.Now()
	for spinUntil := start.Add(inst.callSpin.budget()); time.Now().Before(spinUntil); {
		select {
		case reply := <-ev.reply:
			inst.callSpin.observe(time.Since(start))
			return reply, nil
		default:
			runtime.Gosched()
		}
	}
	timer := time.NewTimer(sqlFunctionDeadline)
	defer timer.Stop()
	select {
	case reply := <-ev.reply:
		inst.callSpin.observe(time.Since(start))
		return reply, nil
	case <-inst.dead:
		select {
		case reply := <-ev.reply:
			return reply, nil
		default:
		}
		return nil, inst.lostError()
	case <-timer.C:
		inst.abandon(ev)
		return nil, fmt.Errorf("no reply within %v (an SQL function must not use the connection that called it)", sqlFunctionDeadline)
	}
}

var _ sqlFunctionCaller = (*serviceInstance)(nil)
