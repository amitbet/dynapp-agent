// Package sqldriver registers the database/sql driver "dynapp": SQLite in
// the DynApp agent, reached through the host's db.v2 API. Declare
// server.store (and its "databases") and require the "db.v2" capability.
//
//	import (
//		"database/sql"
//		_ "github.com/amitbet/dynapp-agent/wasmserver/sqldriver"
//	)
//
//	db, err := sql.Open("dynapp", "catalog?attach=curation")
//	ro, err := sql.Open("dynapp", "catalog?attach=curation&mode=ro")
//
// DSN: a database name — "main" (the classic db.sqlite) or a name listed
// in server.store "databases" — then optional parameters:
//
//	attach=a,b          attach declared databases under their names
//	                    ("main" attaches db.sqlite as "store")
//	mode=ro             open every connection read-only (SQLite's
//	                    read-only flag on each file)
//	_pragma=name(value) run PRAGMA name=value on every new connection
//	                    (repeatable; _pragma=query_only(1) is mode=ro)
//	_txlock=immediate   BEGIN IMMEDIATE (or deferred, exclusive)
//	pageRows=N          rows per cursor page (1 to 10000; host default 1000)
//
// Every driver.Conn is one host connection handle (at most 16 per server;
// set db.SetMaxOpenConns accordingly). Values scan as int64, float64,
// string, []byte, time.Time or nil, as with modernc.org/sqlite.
package sqldriver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/amitbet/dynapp-agent/wasmserver"
)

// DriverName is the name registered with database/sql.
const DriverName = "dynapp"

func init() {
	sql.Register(DriverName, Driver{})
}

// Driver is the database/sql driver.
type Driver struct{}

// Open opens one connection for dsn.
func (Driver) Open(dsn string) (driver.Conn, error) {
	connector, err := NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return connector.Connect(context.Background())
}

// OpenConnector parses dsn once for every connection of a pool.
func (Driver) OpenConnector(dsn string) (driver.Connector, error) {
	return NewConnector(dsn)
}

// Connector opens connections for one DSN; use it with sql.OpenDB.
type Connector struct {
	main     string
	attach   []string
	readOnly bool
	pragmas  []string
	begin    string
	pageRows int
}

var (
	namePattern   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	pragmaPattern = regexp.MustCompile(`^([a-z_]+)\(([A-Za-z0-9_.+-]*)\)$`)
)

// NewConnector parses dsn.
func NewConnector(dsn string) (*Connector, error) {
	name, rawQuery, _ := strings.Cut(dsn, "?")
	if !namePattern.MatchString(name) {
		return nil, fmt.Errorf("sqldriver: DSN %q must start with main or a declared database name", dsn)
	}
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, fmt.Errorf("sqldriver: DSN parameters: %v", err)
	}
	c := &Connector{main: name, begin: "BEGIN"}
	for key, values := range query {
		for _, value := range values {
			switch key {
			case "attach":
				for _, item := range strings.Split(value, ",") {
					if item = strings.TrimSpace(item); item != "" {
						c.attach = append(c.attach, item)
					}
				}
			case "mode":
				switch value {
				case "ro":
					c.readOnly = true
				case "rw", "rwc":
				default:
					return nil, fmt.Errorf("sqldriver: mode must be ro or rw")
				}
			case "_pragma":
				match := pragmaPattern.FindStringSubmatch(strings.ReplaceAll(value, " ", ""))
				if match == nil {
					return nil, fmt.Errorf("sqldriver: invalid _pragma %q", value)
				}
				if match[1] == "query_only" {
					c.readOnly = match[2] != "0" && !strings.EqualFold(match[2], "false") && !strings.EqualFold(match[2], "off")
					continue
				}
				c.pragmas = append(c.pragmas, "PRAGMA "+match[1]+"="+match[2])
			case "_txlock":
				switch strings.ToLower(value) {
				case "deferred":
					c.begin = "BEGIN DEFERRED"
				case "immediate":
					c.begin = "BEGIN IMMEDIATE"
				case "exclusive":
					c.begin = "BEGIN EXCLUSIVE"
				default:
					return nil, fmt.Errorf("sqldriver: _txlock must be deferred, immediate or exclusive")
				}
			case "pageRows":
				n, err := strconv.Atoi(value)
				if err != nil || n < 1 || n > 10000 {
					return nil, fmt.Errorf("sqldriver: pageRows must be 1 to 10000")
				}
				c.pageRows = n
			default:
				return nil, fmt.Errorf("sqldriver: unknown DSN parameter %q", key)
			}
		}
	}
	return c, nil
}

// Driver returns the dynapp driver.
func (c *Connector) Driver() driver.Driver { return Driver{} }

// Connect opens a host connection handle.
func (c *Connector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := map[string]any{}
	if c.main != "main" {
		args["main"] = c.main
	}
	if len(c.attach) > 0 {
		args["attach"] = c.attach
	}
	if c.readOnly {
		args["readOnly"] = true
	}
	if decl := registeredFunctions(); decl != nil {
		args["functions"] = decl
		args["functionWire"] = functionWire
	}
	payload, _ := json.Marshal(args)
	raw, err := wasmserver.CallRaw("db.open", payload)
	if err != nil {
		return nil, err
	}
	var opened struct {
		Conn int64 `json:"conn"`
	}
	if err := json.Unmarshal(raw, &opened); err != nil || opened.Conn == 0 {
		return nil, errors.New("sqldriver: invalid db.open reply")
	}
	cn := &conn{id: opened.Conn, connector: c}
	for _, pragma := range c.pragmas {
		if _, err := cn.exec(pragma, nil); err != nil {
			_ = cn.Close()
			return nil, err
		}
	}
	return cn, nil
}

// conn is one host connection handle.
type conn struct {
	id        int64
	connector *Connector
	closed    bool
	bad       bool
}

var (
	_ driver.Conn               = (*conn)(nil)
	_ driver.ConnBeginTx        = (*conn)(nil)
	_ driver.ConnPrepareContext = (*conn)(nil)
	_ driver.ExecerContext      = (*conn)(nil)
	_ driver.QueryerContext     = (*conn)(nil)
	_ driver.Pinger             = (*conn)(nil)
	_ driver.SessionResetter    = (*conn)(nil)
	_ driver.Validator          = (*conn)(nil)
	_ driver.NamedValueChecker  = (*conn)(nil)
)

func (c *conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if c.closed || c.bad {
		return nil, driver.ErrBadConn
	}
	return &stmt{c: c, query: query}, nil
}

func (c *conn) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	_, err := wasmserver.CallRaw("db.close", append(strconv.AppendInt([]byte(`{"conn":`), c.id, 10), '}'))
	return err
}

func (c *conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx starts a transaction. SQLite transactions are serializable; a
// read-only transaction also sets PRAGMA query_only until it ends.
func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	statement := c.connector.begin
	readOnly := opts.ReadOnly && !c.connector.readOnly
	if opts.ReadOnly {
		statement = "BEGIN"
	}
	if readOnly {
		statement += "; PRAGMA query_only=ON"
	}
	if _, err := c.exec(statement, nil); err != nil {
		return nil, err
	}
	return &tx{c: c, readOnly: readOnly}, nil
}

func (c *conn) Ping(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed || c.bad {
		return driver.ErrBadConn
	}
	_, err := c.exec("SELECT 1", nil)
	return err
}

func (c *conn) ResetSession(ctx context.Context) error {
	if c.closed || c.bad {
		return driver.ErrBadConn
	}
	return nil
}

func (c *conn) IsValid() bool { return !c.closed && !c.bad }

// CheckNamedValue accepts the SQLite value types and leaves the rest to
// database/sql's default conversion.
func (c *conn) CheckNamedValue(value *driver.NamedValue) error {
	switch value.Value.(type) {
	case nil, int64, float64, bool, string, []byte, time.Time:
		return nil
	}
	return driver.ErrSkip
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.exec(query, args)
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.query(ctx, query, args)
}

// call runs a host op on this connection and maps a lost handle to
// driver.ErrBadConn (the statement did not run).
func (c *conn) call(op string, payload []byte) (json.RawMessage, error) {
	_, raw, err := c.callBinary(op, payload)
	return raw, err
}

func (c *conn) callBinary(op string, payload []byte) ([]byte, json.RawMessage, error) {
	if c.closed || c.bad {
		return nil, nil, driver.ErrBadConn
	}
	data, raw, err := wasmserver.CallBinary(op, payload)
	if err != nil {
		var coded *wasmserver.Error
		if errors.As(err, &coded) && coded.Code == "BadConnection" {
			c.bad = true
			return nil, nil, driver.ErrBadConn
		}
		return nil, nil, err
	}
	return data, raw, nil
}

func (c *conn) request(query string, args []driver.NamedValue, typed bool) ([]byte, error) {
	buf := make([]byte, 0, 64+len(query))
	buf = append(buf, `{"conn":`...)
	buf = strconv.AppendInt(buf, c.id, 10)
	buf = append(buf, `,"sql":`...)
	buf = appendJSONString(buf, query)
	if len(args) > 0 {
		var err error
		buf = append(buf, `,"params":`...)
		if buf, err = appendParams(buf, args); err != nil {
			return nil, err
		}
	}
	if typed {
		buf = append(buf, `,"typed":true,"raw":true`...)
		if c.connector.pageRows > 0 {
			buf = append(buf, `,"pageRows":`...)
			buf = strconv.AppendInt(buf, int64(c.connector.pageRows), 10)
		}
	}
	return append(buf, '}'), nil
}

func (c *conn) exec(query string, args []driver.NamedValue) (driver.Result, error) {
	payload, err := c.request(query, args, false)
	if err != nil {
		return nil, err
	}
	raw, err := c.call("db.exec", payload)
	if err != nil {
		return nil, err
	}
	var result struct {
		Changes         int64 `json:"changes"`
		LastInsertRowid int64 `json:"lastInsertRowid"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, errors.New("sqldriver: invalid db.exec reply")
	}
	return execResult(result), nil
}

func (c *conn) query(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	payload, err := c.request(query, args, true)
	if err != nil {
		return nil, err
	}
	data, raw, err := c.callBinary("db.query", payload)
	if err != nil {
		return nil, err
	}
	r := &rows{c: c, ctx: ctx}
	if err := r.read(data, raw, true); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

type execResult struct {
	Changes         int64
	LastInsertRowid int64
}

func (r execResult) LastInsertId() (int64, error) { return r.LastInsertRowid, nil }
func (r execResult) RowsAffected() (int64, error) { return r.Changes, nil }

type stmt struct {
	c     *conn
	query string
}

var (
	_ driver.StmtExecContext  = (*stmt)(nil)
	_ driver.StmtQueryContext = (*stmt)(nil)
)

func (s *stmt) Close() error  { return nil }
func (s *stmt) NumInput() int { return -1 }

func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), named(args))
}

func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), named(args))
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.c.ExecContext(ctx, s.query, args)
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.c.QueryContext(ctx, s.query, args)
}

func named(args []driver.Value) []driver.NamedValue {
	list := make([]driver.NamedValue, len(args))
	for i, value := range args {
		list[i] = driver.NamedValue{Ordinal: i + 1, Value: value}
	}
	return list
}

type tx struct {
	c        *conn
	readOnly bool
}

func (t *tx) Commit() error {
	_, err := t.c.exec(t.end("COMMIT"), nil)
	if err != nil && !errors.Is(err, driver.ErrBadConn) {
		// Like modernc: never leave the connection inside a transaction.
		_, _ = t.c.exec(t.end("ROLLBACK"), nil)
	}
	return err
}

func (t *tx) Rollback() error {
	_, err := t.c.exec(t.end("ROLLBACK"), nil)
	return err
}

func (t *tx) end(statement string) string {
	if t.readOnly {
		return statement + "; PRAGMA query_only=OFF"
	}
	return statement
}

// rows reads a typed query page by page.
type rows struct {
	c       *conn
	ctx     context.Context
	columns []string
	types   []string
	page    []driver.Value
	width   int
	pos     int
	cursor  int64
}

var (
	_ driver.Rows                           = (*rows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*rows)(nil)
)

func (r *rows) Columns() []string { return r.columns }

func (r *rows) ColumnTypeDatabaseTypeName(index int) string {
	if index < len(r.types) {
		return r.types[index]
	}
	return ""
}

func (r *rows) Close() error {
	if r.cursor == 0 {
		return nil
	}
	cursor := r.cursor
	r.cursor, r.page = 0, nil
	_, err := wasmserver.CallRaw("db.closeCursor", append(strconv.AppendInt([]byte(`{"cursor":`), cursor, 10), '}'))
	return err
}

func (r *rows) Next(dest []driver.Value) error {
	for r.pos+r.width > len(r.page) || r.width == 0 {
		if r.cursor == 0 {
			return io.EOF
		}
		if err := r.ctx.Err(); err != nil {
			return err
		}
		data, raw, err := r.c.callBinary("db.next", append(strconv.AppendInt([]byte(`{"raw":true,"cursor":`), r.cursor, 10), '}'))
		if err != nil {
			r.cursor = 0
			return err
		}
		if err := r.read(data, raw, false); err != nil {
			return err
		}
	}
	copy(dest, r.page[r.pos:r.pos+r.width])
	r.pos += r.width
	return nil
}
