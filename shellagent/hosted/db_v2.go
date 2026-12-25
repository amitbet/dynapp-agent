package hosted

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"modernc.org/sqlite"
)

// Database v2 host side: connection handles (db.open / db.close), typed
// values, cursors (db.next / db.closeCursor) and the classic db.exec /
// db.query with an optional conn. See docs/contract-db-v2.md.

const (
	maxDBHandles    = 16
	maxDBCursors    = 64
	defaultPageRows = 1000
	maxPageRows     = 10000
	maxPageBytes    = 4 << 20
)

// rawReply is a host result that is already JSON; encodeReply splices it
// into the envelope without re-encoding.
type rawReply []byte

// dbState holds a hostAPI's connection handles and cursors. Lock order:
// dbHandle.mu before dbState.mu.
type dbState struct {
	mu      sync.Mutex
	handles map[int64]*dbHandle
	cursors map[int64]*dbCursor
	nextID  int64
	open    int       // named handles, counting those being opened
	def     *dbHandle // the default connection (id 0), once used
}

// dbHandle is one SQLite connection. mu serializes every statement and
// cursor page on it, so host goroutines may use it concurrently.
type dbHandle struct {
	mu    sync.Mutex
	id    int64
	db    *sql.DB // nil for the default handle, which hostAPI owns
	conn  *sql.Conn
	guard bool // refuse DETACH (attachments are fixed)
	// functions are the SQL function bindings created on this connection
	// (db_functions.go); released when it closes.
	functions []uintptr
	closed    bool
	cursors   map[int64]*dbCursor
}

// dbCursor is an open typed query. pending means rows is positioned on a
// row that has not been sent yet.
type dbCursor struct {
	id       int64
	owner    *dbHandle
	rows     *sql.Rows
	cancel   context.CancelFunc
	values   []any
	pointers []any
	pageRows int
	pending  bool
	lastPage int // bytes in the previous page, to size the next one
}

func errBadConnection() error {
	return &hostError{Code: "BadConnection", Message: "unknown or closed database connection"}
}

func errBadCursor() error {
	return &hostError{Code: "BadCursor", Message: "unknown or closed database cursor"}
}

// dbOp serves every db.* host function.
func (h *hostAPI) dbOp(ctx context.Context, op string, payload json.RawMessage) (any, error) {
	if !h.spec.Has(PermStore) {
		return nil, denied(PermStore)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	switch op {
	case "db.open":
		return h.dbOpen(ctx, payload)
	case "db.close":
		var args struct {
			Conn int64 `json:"conn"`
		}
		if err := decodeArgs(payload, &args); err != nil {
			return nil, err
		}
		h.dbs.mu.Lock()
		hd := h.dbs.handles[args.Conn]
		h.dbs.mu.Unlock()
		if hd != nil {
			h.closeHandle(hd)
		}
		return nil, nil
	case "db.next", "db.closeCursor":
		var args struct {
			Cursor int64 `json:"cursor"`
			Raw    bool  `json:"raw"`
		}
		if err := decodeArgs(payload, &args); err != nil {
			return nil, err
		}
		h.dbs.mu.Lock()
		cursor := h.dbs.cursors[args.Cursor]
		h.dbs.mu.Unlock()
		if op == "db.closeCursor" {
			if cursor != nil {
				cursor.owner.mu.Lock()
				h.closeCursorLocked(cursor)
				cursor.owner.mu.Unlock()
			}
			return nil, nil
		}
		if cursor == nil {
			return nil, errBadCursor()
		}
		return h.dbNext(ctx, cursor, args.Raw)
	}
	var args struct {
		SQL      string `json:"sql"`
		Params   any    `json:"params"`
		Conn     int64  `json:"conn"`
		Typed    bool   `json:"typed"`
		PageRows int    `json:"pageRows"`
		// Raw asks for a row frame (db_frame.go).
		Raw bool `json:"raw"`
	}
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	if args.PageRows < 0 || args.PageRows > maxPageRows {
		return nil, invalid("pageRows must be 1 to %d", maxPageRows)
	}
	if args.PageRows == 0 {
		args.PageRows = defaultPageRows
	}
	params, err := sqlParams(args.Params)
	if err != nil {
		return nil, err
	}
	hd, err := h.dbHandleFor(args.Conn)
	if err != nil {
		return nil, err
	}
	hd.mu.Lock()
	defer hd.mu.Unlock()
	if hd.closed {
		return nil, errBadConnection()
	}
	if hd.guard && sqlDetaches(args.SQL) {
		return nil, &hostError{Code: "SQLiteError", Message: "DETACH is not allowed on this connection"}
	}
	switch {
	case op == "db.exec":
		return execOn(ctx, hd.conn, args.SQL, params)
	case !args.Typed && args.Raw:
		return queryRaw(ctx, hd.conn, args.SQL, params)
	case !args.Typed:
		return queryUntyped(ctx, hd.conn, args.SQL, params)
	}
	return h.queryTyped(ctx, hd, args.SQL, params, args.PageRows, args.Raw)
}

// dbHandleFor returns handle id, or the default connection for 0.
func (h *hostAPI) dbHandleFor(id int64) (*dbHandle, error) {
	if id != 0 {
		h.dbs.mu.Lock()
		hd := h.dbs.handles[id]
		h.dbs.mu.Unlock()
		if hd == nil {
			return nil, errBadConnection()
		}
		return hd, nil
	}
	conn, err := h.database()
	if err != nil {
		return nil, err
	}
	h.dbs.mu.Lock()
	defer h.dbs.mu.Unlock()
	if h.dbs.def == nil {
		h.dbs.def = &dbHandle{conn: conn, cursors: map[int64]*dbCursor{}}
	}
	return h.dbs.def, nil
}

func (h *hostAPI) dbOpen(ctx context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Main      string            `json:"main"`
		Attach    []string          `json:"attach"`
		ReadOnly  bool              `json:"readOnly"`
		Functions []sqlFunctionSpec `json:"functions"`
		// FunctionWire selects how function calls travel (db_functions_frame.go).
		FunctionWire string `json:"functionWire"`
	}
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	var caller sqlFunctionCaller
	if len(args.Functions) > 0 {
		if err := validateSQLFunctions(args.Functions); err != nil {
			return nil, err
		}
		if caller = sqlFunctionCallerFrom(ctx); caller == nil {
			return nil, errFunctionsNeedService()
		}
		if err := checkSQLFunctionWire(args.FunctionWire, caller); err != nil {
			return nil, err
		}
	}
	main := args.Main
	if main == "" {
		main = "main"
	}
	if main != "main" && !h.spec.HasDatabase(main) {
		return nil, &hostError{Code: "PermissionDenied", Message: fmt.Sprintf("server.store does not declare database %q", main)}
	}
	if len(args.Attach) > maxNamedDatabases {
		return nil, invalid("attach lists at most %d databases", maxNamedDatabases)
	}
	seen := map[string]bool{main: true}
	for _, name := range args.Attach {
		if seen[name] {
			return nil, invalid("database %q is already on this connection", name)
		}
		seen[name] = true
		if name != "main" && !h.spec.HasDatabase(name) {
			return nil, &hostError{Code: "PermissionDenied", Message: fmt.Sprintf("server.store does not declare database %q", name)}
		}
	}
	h.dbs.mu.Lock()
	if h.dbs.open >= maxDBHandles {
		h.dbs.mu.Unlock()
		return nil, &hostError{Code: "LimitExceeded", Message: fmt.Sprintf("at most %d open database connections", maxDBHandles)}
	}
	h.dbs.open++
	h.dbs.mu.Unlock()
	hd, err := h.openHandle(main, args.Attach, args.ReadOnly)
	if err == nil && len(args.Functions) > 0 {
		if err = installSQLFunctions(hd, caller, args.Functions, args.FunctionWire == sqlFunctionWireFrames); err != nil {
			hd.closeConn()
		}
	}
	h.dbs.mu.Lock()
	defer h.dbs.mu.Unlock()
	if err != nil {
		h.dbs.open--
		return nil, err
	}
	if h.dbs.handles == nil {
		h.dbs.handles = map[int64]*dbHandle{}
	}
	h.dbs.nextID++
	hd.id = h.dbs.nextID
	h.dbs.handles[hd.id] = hd
	return map[string]any{"conn": hd.id}, nil
}

func sqliteDSN(path string) string {
	return "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
}

// sqliteReadOnlyURI opens path with SQLite's own read-only flag: no SQL
// on the connection can write it, and opening it changes nothing (no
// journal-mode switch). It reads a WAL database, including while a
// writer has it open.
func sqliteReadOnlyURI(path string) string {
	return "file:" + filepath.ToSlash(path) + "?mode=ro"
}

// ensureDatabase creates an empty WAL database at path if there is none,
// so a read-only handle can open a declared database before any writer
// has.
func ensureDatabase(path string) error {
	if _, err := os.Stat(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return err
	}
	defer db.Close()
	return db.Ping()
}

func (h *hostAPI) openHandle(main string, attach []string, readOnly bool) (*dbHandle, error) {
	if err := os.MkdirAll(filepath.Join(h.dataDir, "databases"), 0o700); err != nil {
		return nil, &hostError{Code: "DatabaseError", Message: err.Error()}
	}
	dsn := sqliteDSN(databaseFile(h.dataDir, main))
	if readOnly {
		for _, name := range append([]string{main}, attach...) {
			if err := ensureDatabase(databaseFile(h.dataDir, name)); err != nil {
				return nil, &hostError{Code: "DatabaseError", Message: err.Error()}
			}
		}
		dsn = sqliteReadOnlyURI(databaseFile(h.dataDir, main)) + "&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, &hostError{Code: "DatabaseError", Message: err.Error()}
	}
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, dbError(err)
	}
	fail := func(err error) (*dbHandle, error) {
		_ = conn.Close()
		_ = db.Close()
		return nil, dbError(err)
	}
	for _, name := range attach {
		schema := name
		if name == "main" {
			schema = storeSchema
		}
		file := databaseFile(h.dataDir, name)
		if readOnly {
			if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS "`+schema+`"`, sqliteReadOnlyURI(file)); err != nil {
				return fail(err)
			}
			continue
		}
		if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS "`+schema+`"`, file); err != nil {
			return fail(err)
		}
		var mode string
		if err := conn.QueryRowContext(ctx, `PRAGMA "`+schema+`".journal_mode=WAL`).Scan(&mode); err != nil {
			return fail(err)
		}
	}
	// SQL can never attach anything else: not ATTACH, not VACUUM INTO.
	if _, err := sqlite.Limit(conn, sqliteLimitAttached, len(attach)); err != nil {
		return fail(err)
	}
	if readOnly {
		// The files are read-only already; this also refuses temp tables.
		// SQL may turn it off, which reaches no file.
		if _, err := conn.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
			return fail(err)
		}
	}
	return &dbHandle{db: db, conn: conn, guard: true, cursors: map[int64]*dbCursor{}}, nil
}

func (h *hostAPI) closeHandle(hd *dbHandle) {
	hd.mu.Lock()
	if !hd.closed {
		hd.closed = true
		for _, cursor := range hd.cursors {
			h.closeCursorLocked(cursor)
		}
		if hd.db != nil {
			hd.closeConn()
		}
	}
	hd.mu.Unlock()
	if hd.db == nil {
		return
	}
	h.dbs.mu.Lock()
	if h.dbs.handles[hd.id] == hd {
		delete(h.dbs.handles, hd.id)
		h.dbs.open--
	}
	h.dbs.mu.Unlock()
}

func (h *hostAPI) namedHandles() []*dbHandle {
	h.dbs.mu.Lock()
	defer h.dbs.mu.Unlock()
	list := make([]*dbHandle, 0, len(h.dbs.handles))
	for _, hd := range h.dbs.handles {
		list = append(list, hd)
	}
	return list
}

// closeDatabases closes every handle and cursor (hostAPI.close). The
// caller closes the default connection itself.
func (h *hostAPI) closeDatabases() {
	for _, hd := range h.namedHandles() {
		h.closeHandle(hd)
	}
	h.dbs.mu.Lock()
	def := h.dbs.def
	h.dbs.mu.Unlock()
	if def != nil {
		def.mu.Lock()
		for _, cursor := range def.cursors {
			h.closeCursorLocked(cursor)
		}
		def.closed = true
		def.mu.Unlock()
	}
}

// resetDatabases forgets everything a crashed runtime held: handles and
// cursors close and an open transaction on the default connection rolls
// back. The default connection stays open.
func (h *hostAPI) resetDatabases() {
	for _, hd := range h.namedHandles() {
		h.closeHandle(hd)
	}
	h.dbs.mu.Lock()
	def := h.dbs.def
	h.dbs.mu.Unlock()
	if def != nil {
		def.mu.Lock()
		for _, cursor := range def.cursors {
			h.closeCursorLocked(cursor)
		}
		if !def.closed {
			_, _ = def.conn.ExecContext(context.Background(), "ROLLBACK")
		}
		def.mu.Unlock()
	}
}

// rollbackHandles rolls back open transactions on named handles and
// reports whether there was one (isolated workers).
func (h *hostAPI) rollbackHandles() bool {
	found := false
	for _, hd := range h.namedHandles() {
		hd.mu.Lock()
		if !hd.closed {
			if _, err := hd.conn.ExecContext(context.Background(), "ROLLBACK"); err == nil {
				found = true
			}
		}
		hd.mu.Unlock()
	}
	return found
}

// ---- typed queries and cursors ----

func (h *hostAPI) queryTyped(ctx context.Context, hd *dbHandle, statement string, args []any, pageRows int, raw bool) (any, error) {
	// The rows outlive this call when a cursor remains, so they run on their
	// own context; the call's context cancels them only while it lasts.
	// Without a cancellable call context, skip the per-query goroutines
	// database/sql and modernc start for a cancellable one.
	rowsCtx, cancel := context.Background(), context.CancelFunc(func() {})
	stop := func() bool { return true }
	if ctx.Done() != nil {
		rowsCtx, cancel = context.WithCancel(context.Background())
		stop = context.AfterFunc(ctx, cancel)
	}
	rows, err := hd.conn.QueryContext(rowsCtx, statement, args...)
	if err != nil {
		stop()
		cancel()
		return nil, dbError(err)
	}
	cursor := &dbCursor{owner: hd, rows: rows, cancel: cancel, pageRows: pageRows}
	columns, err := rows.Columns()
	if err != nil {
		stop()
		cursor.release()
		return nil, dbError(err)
	}
	types, _ := rows.ColumnTypes()
	cursor.values = make([]any, len(columns))
	cursor.pointers = make([]any, len(columns))
	for i := range cursor.values {
		cursor.pointers[i] = &cursor.values[i]
	}
	if raw {
		names := make([]string, len(columns))
		for i := range min(len(types), len(names)) {
			names[i] = types[i].DatabaseTypeName()
		}
		return h.finishPage(ctx, cursor, appendFrameHeader(make([]byte, 0, 1024), columns, names), stop, true)
	}
	buf := make([]byte, 0, 1024)
	buf = append(buf, `{"columns":[`...)
	for i, column := range columns {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = appendJSONString(buf, column)
	}
	buf = append(buf, `],"types":[`...)
	for i, typ := range types {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = appendJSONString(buf, typ.DatabaseTypeName())
	}
	return h.finishPage(ctx, cursor, append(buf, `],"rows":`...), stop, false)
}

// finishPage appends a page of rows to buf, a started JSON reply or row
// frame, and registers or closes the cursor. The owner's mu is held.
func (h *hostAPI) finishPage(ctx context.Context, cursor *dbCursor, buf []byte, stop func() bool, raw bool) (any, error) {
	page := cursor.page
	if raw {
		page = cursor.framePage
	}
	buf, more, err := page(buf)
	cursor.lastPage = len(buf)
	if !stop() && err == nil {
		err = context.Cause(ctx)
	}
	if err != nil {
		h.closeCursorLocked(cursor)
		return nil, dbError(err)
	}
	if more && cursor.id == 0 {
		if err := h.registerCursor(cursor.owner, cursor); err != nil {
			cursor.release()
			return nil, err
		}
	}
	if raw {
		if more {
			binary.LittleEndian.PutUint64(buf, uint64(cursor.id))
		}
	} else if more {
		buf = append(buf, `,"cursor":`...)
		buf = strconv.AppendInt(buf, cursor.id, 10)
	}
	if !more {
		h.closeCursorLocked(cursor)
	}
	if raw {
		return binaryReply(buf), nil
	}
	return rawReply(append(buf, '}')), nil
}

func (h *hostAPI) dbNext(ctx context.Context, cursor *dbCursor, raw bool) (any, error) {
	hd := cursor.owner
	hd.mu.Lock()
	defer hd.mu.Unlock()
	if cursor.rows == nil {
		return nil, errBadCursor()
	}
	stop := func() bool { return true }
	if ctx.Done() != nil {
		stop = context.AfterFunc(ctx, cursor.cancel)
	}
	buf := make([]byte, 0, cursor.lastPage+cursor.lastPage/8+64)
	if raw {
		return h.finishPage(ctx, cursor, appendFrameHeader(buf, nil, nil), stop, true)
	}
	return h.finishPage(ctx, cursor, append(buf, `{"rows":`...), stop, false)
}

// registerCursor gives cursor an id. hd.mu is held.
func (h *hostAPI) registerCursor(hd *dbHandle, cursor *dbCursor) error {
	h.dbs.mu.Lock()
	defer h.dbs.mu.Unlock()
	if len(h.dbs.cursors) >= maxDBCursors {
		return &hostError{Code: "LimitExceeded", Message: fmt.Sprintf("at most %d open database cursors; close finished ones", maxDBCursors)}
	}
	if h.dbs.cursors == nil {
		h.dbs.cursors = map[int64]*dbCursor{}
	}
	h.dbs.nextID++
	cursor.id = h.dbs.nextID
	h.dbs.cursors[cursor.id] = cursor
	hd.cursors[cursor.id] = cursor
	return nil
}

// closeCursorLocked closes cursor; its owner's mu is held.
func (h *hostAPI) closeCursorLocked(cursor *dbCursor) {
	if cursor.rows == nil {
		return
	}
	cursor.release()
	delete(cursor.owner.cursors, cursor.id)
	h.dbs.mu.Lock()
	delete(h.dbs.cursors, cursor.id)
	h.dbs.mu.Unlock()
}

func (c *dbCursor) release() {
	if c.rows != nil {
		_ = c.rows.Close()
		c.rows = nil
	}
	c.cancel()
}

// page appends a JSON array of up to pageRows rows (about maxPageBytes at
// most) and reports whether rows remain.
func (c *dbCursor) page(buf []byte) ([]byte, bool, error) {
	start := len(buf)
	buf = append(buf, '[')
	for count := 0; ; count++ {
		row, more, err := c.next(count, len(buf)-start)
		if !row {
			return append(buf, ']'), more, err
		}
		if count > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, '[')
		for i, value := range c.values {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = appendTypedValue(buf, value)
			c.values[i] = nil
		}
		buf = append(buf, ']')
	}
}

// framePage is page for a row frame: buf ends with the row count to fill in.
func (c *dbCursor) framePage(buf []byte) ([]byte, bool, error) {
	start := len(buf)
	for count := 0; ; count++ {
		row, more, err := c.next(count, len(buf)-start)
		if !row {
			binary.LittleEndian.PutUint32(buf[start-4:], uint32(count))
			return buf, more, err
		}
		for i, value := range c.values {
			buf = appendTypedCell(buf, value)
			c.values[i] = nil
		}
	}
}

// next scans the next row into c.values for a page that holds count rows
// in size bytes. Without a row, more tells a full page from the end.
func (c *dbCursor) next(count, size int) (row, more bool, err error) {
	if !c.pending && !c.rows.Next() {
		return false, false, c.rows.Err()
	}
	if count >= c.pageRows || size >= maxPageBytes {
		c.pending = true
		return false, true, nil
	}
	c.pending = false
	if err := c.rows.Scan(c.pointers...); err != nil {
		return false, false, err
	}
	return true, false, nil
}

// appendTypedValue encodes one SQLite value in the db.v2 typed form.
func appendTypedValue(buf []byte, value any) []byte {
	switch v := value.(type) {
	case nil:
		return append(buf, "null"...)
	case int64:
		return strconv.AppendInt(buf, v, 10)
	case float64:
		return appendTypedFloat(buf, v)
	case string:
		return appendJSONString(buf, v)
	case []byte:
		buf = append(buf, `{"b":"`...)
		buf = base64.StdEncoding.AppendEncode(buf, v)
		return append(buf, `"}`...)
	case time.Time:
		buf = append(buf, `{"t":"`...)
		buf = v.AppendFormat(buf, time.RFC3339Nano)
		return append(buf, `"}`...)
	case bool:
		if v {
			return append(buf, '1')
		}
		return append(buf, '0')
	}
	data, _ := json.Marshal(value)
	return append(buf, data...)
}

// appendTypedFloat always writes a '.' or an exponent, so readers can tell
// a REAL from an INTEGER. Infinities are ±1e999; NaN is null.
func appendTypedFloat(buf []byte, v float64) []byte {
	switch {
	case math.IsNaN(v):
		return append(buf, "null"...)
	case math.IsInf(v, 1):
		return append(buf, "1e999"...)
	case math.IsInf(v, -1):
		return append(buf, "-1e999"...)
	}
	start := len(buf)
	buf = strconv.AppendFloat(buf, v, 'g', -1, 64)
	for _, c := range buf[start:] {
		if c == '.' || c == 'e' {
			return buf
		}
	}
	return append(buf, ".0"...)
}

// appendJSONString appends s as a JSON string. Invalid UTF-8 becomes
// U+FFFD, as encoding/json does.
func appendJSONString(buf []byte, s string) []byte {
	const hex = "0123456789abcdef"
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	buf = append(buf, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		buf = append(buf, s[start:i]...)
		switch c {
		case '"', '\\':
			buf = append(buf, '\\', c)
		case '\n':
			buf = append(buf, '\\', 'n')
		case '\r':
			buf = append(buf, '\\', 'r')
		case '\t':
			buf = append(buf, '\\', 't')
		default:
			buf = append(buf, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		}
		start = i + 1
	}
	buf = append(buf, s[start:]...)
	return append(buf, '"')
}

// sqlDetaches reports whether SQL contains a DETACH keyword outside string
// literals, quoted identifiers and comments.
func sqlDetaches(s string) bool {
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			i = skipQuoted(s, i+1, c)
		case c == '[':
			if end := strings.IndexByte(s[i:], ']'); end >= 0 {
				i += end + 1
			} else {
				i = len(s)
			}
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			if end := strings.IndexByte(s[i:], '\n'); end >= 0 {
				i += end + 1
			} else {
				i = len(s)
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			if end := strings.Index(s[i+2:], "*/"); end >= 0 {
				i += end + 4
			} else {
				i = len(s)
			}
		case wordByte(c):
			start := i
			for i < len(s) && wordByte(s[i]) {
				i++
			}
			if strings.EqualFold(s[start:i], "detach") {
				return true
			}
		default:
			i++
		}
	}
	return false
}

func wordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$' || c >= 0x80
}

// skipQuoted returns the index after the quote that closes a literal
// starting at i (a doubled quote is an escaped one).
func skipQuoted(s string, i int, quote byte) int {
	for i < len(s) {
		if s[i] == quote {
			if i+1 < len(s) && s[i+1] == quote {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return len(s)
}

// ---- params, exec and untyped queries ----

func sqlParams(params any) ([]any, error) {
	switch typed := params.(type) {
	case nil:
		return nil, nil
	case []any:
		result := make([]any, 0, len(typed))
		for _, value := range typed {
			converted, err := sqlValue(value)
			if err != nil {
				return nil, err
			}
			result = append(result, converted)
		}
		return result, nil
	case map[string]any:
		result := make([]any, 0, len(typed))
		for name, value := range typed {
			converted, err := sqlValue(value)
			if err != nil {
				return nil, err
			}
			result = append(result, sql.Named(strings.TrimLeft(name, ":@$"), converted))
		}
		return result, nil
	}
	return nil, invalid("params must be an array or an object")
}

func sqlValue(value any) (any, error) {
	switch typed := value.(type) {
	case nil, string, bool:
		return typed, nil
	case json.Number:
		if integer, err := typed.Int64(); err == nil {
			return integer, nil
		}
		number, err := strconv.ParseFloat(string(typed), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, invalid("invalid number %s", typed)
		}
		return number, nil
	case map[string]any:
		if len(typed) == 1 {
			if encoded, ok := typed["b"].(string); ok {
				data, err := base64.StdEncoding.DecodeString(encoded)
				if err != nil {
					return nil, invalid("blob parameter is not base64")
				}
				if data == nil {
					data = []byte{}
				}
				return data, nil
			}
			if text, ok := typed["t"].(string); ok {
				at, err := time.Parse(time.RFC3339Nano, text)
				if err != nil {
					return nil, invalid("time parameter is not RFC 3339")
				}
				return at, nil
			}
		}
	}
	return nil, invalid(`SQL parameters must be strings, numbers, booleans, null, {"b": base64} or {"t": RFC 3339}`)
}

func dbError(err error) error {
	var he *hostError
	if errors.As(err, &he) {
		return he
	}
	return &hostError{Code: "SQLiteError", Message: err.Error()}
}

func execOn(ctx context.Context, conn *sql.Conn, statement string, args []any) (any, error) {
	result, err := conn.ExecContext(ctx, statement, args...)
	if err != nil {
		return nil, dbError(err)
	}
	changes, _ := result.RowsAffected()
	last, _ := result.LastInsertId()
	return map[string]any{"changes": changes, "lastInsertRowid": last}, nil
}

// queryUntyped is the classic db.query result: objects keyed by column,
// at most maxQueryRows.
func queryUntyped(ctx context.Context, conn *sql.Conn, statement string, args []any) (any, error) {
	rows, err := conn.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, dbError(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, dbError(err)
	}
	result := []map[string]any{}
	for rows.Next() {
		if len(result) >= maxQueryRows {
			return nil, errTooManyRows()
		}
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, dbError(err)
		}
		row := make(map[string]any, len(columns))
		for i, column := range columns {
			switch value := values[i].(type) {
			case []byte:
				if utf8.Valid(value) {
					row[column] = string(value)
				} else {
					row[column] = base64.StdEncoding.EncodeToString(value)
				}
			case time.Time:
				row[column] = value.UTC().Format(time.RFC3339Nano)
			default:
				row[column] = value
			}
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, dbError(err)
	}
	return result, nil
}

// closeConn closes a named handle's connection (rolling back an open
// transaction) and releases its SQL function bindings.
func (hd *dbHandle) closeConn() {
	_ = hd.conn.Close()
	_ = hd.db.Close()
	unbindSQLFunctions(hd.functions)
	hd.functions = nil
}
