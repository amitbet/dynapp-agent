// Command sqlfnguest registers SQL scalar functions through
// sqldriver.RegisterFunction and uses them from SELECT lists, WHERE
// clauses, UPSERTs and triggers, for the agent's end-to-end tests. Build
// with -ldflags=-X=main.flavor=b for a second implementation of the same
// functions (a different magic prefix).
package main

import (
	"bytes"
	"compress/zlib"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/amitbet/dynapp-agent/wasmserver"
	_ "github.com/amitbet/dynapp-agent/wasmserver/service"
	"github.com/amitbet/dynapp-agent/wasmserver/sqldriver"
)

var flavor = "a"

func magic() []byte { return []byte("PK1" + flavor) }

func init() {
	sqldriver.RegisterFunction("pack_text", 1, true, func(args []driver.Value) (driver.Value, error) {
		var text string
		switch v := args[0].(type) {
		case nil:
			return nil, nil
		case string:
			text = v
		case []byte:
			text = string(v)
		default:
			text = fmt.Sprint(v)
		}
		var buf bytes.Buffer
		buf.Write(magic())
		w := zlib.NewWriter(&buf)
		_, _ = io.WriteString(w, text)
		_ = w.Close()
		return buf.Bytes(), nil
	})
	sqldriver.RegisterFunction("unpack_text", 1, true, func(args []driver.Value) (driver.Value, error) {
		if args[0] == nil {
			return nil, nil
		}
		data, ok := args[0].([]byte)
		if !ok || !bytes.HasPrefix(data, magic()) {
			return nil, errors.New("not packed by this server")
		}
		r, err := zlib.NewReader(bytes.NewReader(data[4:]))
		if err != nil {
			return nil, err
		}
		text, err := io.ReadAll(r)
		return string(text), err
	})
	sqldriver.RegisterFunction("same_value", 1, true, func(args []driver.Value) (driver.Value, error) {
		return args[0], nil
	})
	sqldriver.RegisterFunction("crash_now", 0, false, func([]driver.Value) (driver.Value, error) {
		os.Exit(3)
		return nil, nil
	})

	var db *sql.DB
	wasmserver.Serve(&wasmserver.Server{
		OnStart: func(*wasmserver.HookContext) error {
			var err error
			db, err = sql.Open("dynapp", "docs")
			db.SetMaxOpenConns(2)
			return err
		},
		Handle: func(req *wasmserver.Request, ctx *wasmserver.Context) (*wasmserver.Response, error) {
			if db == nil {
				return nil, errors.New("onStart did not run")
			}
			result, err := route(db, req)
			if err != nil {
				return wasmserver.JSON(500, map[string]any{"error": err.Error()}), nil
			}
			return wasmserver.JSON(200, result), nil
		},
	})
}

func main() {}

func route(db *sql.DB, req *wasmserver.Request) (any, error) {
	switch req.Path {
	case "/setup":
		n, _ := strconv.Atoi(req.Query["n"])
		if _, err := db.Exec(`CREATE TABLE docs(id INTEGER PRIMARY KEY, body BLOB);
			CREATE TABLE audit(id INTEGER PRIMARY KEY, title TEXT);
			CREATE TRIGGER docs_audit AFTER INSERT ON docs BEGIN
				INSERT INTO audit VALUES (NEW.id, upper(unpack_text(NEW.body)));
			END`); err != nil {
			return nil, err
		}
		tx, err := db.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		for i := 1; i <= n; i++ {
			if _, err := tx.Exec(`INSERT INTO docs(id, body) VALUES (?, pack_text(?))`, i, fmt.Sprintf("row %d of %s", i, flavor)); err != nil {
				return nil, err
			}
		}
		return n, tx.Commit()
	case "/select":
		rows, err := db.Query(`SELECT id, unpack_text(body) FROM docs WHERE unpack_text(body) LIKE ? ORDER BY id`, req.Query["like"])
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var titles []string
		for rows.Next() {
			var id int64
			var title string
			if err := rows.Scan(&id, &title); err != nil {
				return nil, err
			}
			titles = append(titles, title)
		}
		var audited int64
		var first, prefix string
		if err := db.QueryRow(`SELECT count(*), min(title) FROM audit WHERE title LIKE 'ROW %'`).Scan(&audited, &first); err != nil {
			return nil, err
		}
		if err := db.QueryRow(`SELECT CAST(substr(body, 1, 4) AS TEXT) FROM docs WHERE id = 1`).Scan(&prefix); err != nil {
			return nil, err
		}
		return map[string]any{"titles": titles, "audited": audited, "firstAudit": first, "prefix": prefix}, rows.Err()
	case "/upsert":
		if _, err := db.Exec(`INSERT INTO docs(id, body) VALUES (1, pack_text('ignored'))
			ON CONFLICT(id) DO UPDATE SET body = pack_text(unpack_text(docs.body) || '!')`); err != nil {
			return nil, err
		}
		var title string
		err := db.QueryRow(`SELECT unpack_text(body) FROM docs WHERE id = 1`).Scan(&title)
		return title, err
	case "/bench":
		query := `SELECT unpack_text(body) FROM docs`
		switch req.Query["fn"] {
		case "0":
			query = `SELECT body FROM docs`
		case "same":
			query = `SELECT same_value(id) FROM docs`
		}
		started := time.Now()
		rows, err := db.Query(query)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			var value any
			if err := rows.Scan(&value); err != nil {
				return nil, err
			}
			count++
		}
		return map[string]any{"rows": count, "micros": time.Since(started).Microseconds()}, rows.Err()
	case "/foreign":
		// A value packed by another server is refused by this one.
		var title string
		err := db.QueryRow(`SELECT unpack_text(?)`, []byte("PK1z....")).Scan(&title)
		if err == nil {
			return nil, errors.New("accepted a foreign value")
		}
		return err.Error(), nil
	case "/crash":
		_, err := db.Exec(`SELECT crash_now()`)
		return nil, err
	}
	return nil, errors.New("no route " + req.Path)
}
