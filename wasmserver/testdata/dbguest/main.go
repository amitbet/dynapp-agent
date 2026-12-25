// Command dbguest runs database/sql over the sqldriver package (db.v2)
// inside the agent's Wasm sandbox for the agent's end-to-end tests.
package main

import (
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/amitbet/dynapp-agent/wasmserver"
	_ "github.com/amitbet/dynapp-agent/wasmserver/sqldriver"
)

var catalog, ai, readOnly *sql.DB

func open(dsn string) *sql.DB {
	db, err := sql.Open("dynapp", dsn)
	if err != nil {
		panic(err)
	}
	db.SetMaxOpenConns(2)
	return db
}

func init() {
	wasmserver.Serve(&wasmserver.Server{
		OnStart: func(*wasmserver.HookContext) error {
			catalog = open("catalog?attach=curation")
			ai = open("ai?attach=catalog,curation")
			readOnly = open("catalog?attach=curation&mode=ro")
			return nil
		},
		Handle: func(req *wasmserver.Request, ctx *wasmserver.Context) (*wasmserver.Response, error) {
			result, err := route(req.Path)
			if err != nil {
				return nil, err
			}
			return wasmserver.JSON(200, result), nil
		},
	})
}

func main() {}

func vector(seed int) []float32 {
	v := make([]float32, 512)
	for i := range v {
		v[i] = float32(math.Sin(float64(seed*512 + i)))
	}
	return v
}

func encode(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

func decode(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}

func route(path string) (any, error) {
	switch path {
	case "/frames":
		return compareFrames()
	case "/setup":
		_, err := catalog.Exec(`CREATE TABLE photos(id INTEGER PRIMARY KEY, path TEXT NOT NULL, taken DATETIME, score REAL);
			CREATE TABLE curation.likes(photo INTEGER PRIMARY KEY);
			WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 25000)
			INSERT INTO photos SELECT i, printf('photos/%05d.jpg', i), '2024-01-02 03:04:05', i / 4.0 FROM s;
			INSERT INTO curation.likes SELECT id FROM photos WHERE id % 1000 = 0`)
		if err != nil {
			return nil, err
		}
		_, err = ai.Exec(`CREATE TABLE vectors(photo INTEGER PRIMARY KEY, v BLOB NOT NULL)`)
		return "ok", err
	case "/vectors":
		tx, err := ai.Begin()
		if err != nil {
			return nil, err
		}
		insert, err := tx.Prepare(`INSERT INTO vectors(photo, v) VALUES (?, ?)`)
		if err != nil {
			return nil, err
		}
		for id := 1000; id <= 25000; id += 1000 {
			if _, err := insert.Exec(id, encode(vector(id))); err != nil {
				_ = tx.Rollback()
				return nil, err
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		rows, err := ai.Query(`SELECT v.photo, v.v, p.path FROM vectors v JOIN catalog.photos p ON p.id = v.photo
			JOIN curation.likes l ON l.photo = v.photo ORDER BY v.photo`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			var id int
			var blob []byte
			var path string
			if err := rows.Scan(&id, &blob, &path); err != nil {
				return nil, err
			}
			got, want := decode(blob), vector(id)
			if len(got) != len(want) {
				return nil, fmt.Errorf("vector %d has %d dims", id, len(got))
			}
			for i := range got {
				if got[i] != want[i] {
					return nil, fmt.Errorf("vector %d differs at %d", id, i)
				}
			}
			if path != fmt.Sprintf("photos/%05d.jpg", id) {
				return nil, fmt.Errorf("path %q", path)
			}
			count++
		}
		return count, rows.Err()
	case "/scan":
		rows, err := readOnly.Query(`SELECT id, path, taken, score FROM photos ORDER BY id`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var count, sum int64
		var scores float64
		for rows.Next() {
			var id int64
			var path string
			var taken any
			var score float64
			if err := rows.Scan(&id, &path, &taken, &score); err != nil {
				return nil, err
			}
			if count == 0 {
				if _, ok := taken.(interface{ Year() int }); !ok {
					return nil, fmt.Errorf("taken scanned as %T", taken)
				}
			}
			count++
			sum += id
			scores += score
		}
		return map[string]any{"count": count, "sum": sum, "scores": scores}, rows.Err()
	case "/tx":
		tx, err := catalog.Begin()
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`INSERT INTO photos(id, path) VALUES (30001, 'committed')`); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		tx, err = catalog.Begin()
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`INSERT INTO photos(id, path) VALUES (30002, 'rolled back')`); err != nil {
			return nil, err
		}
		if err := tx.Rollback(); err != nil {
			return nil, err
		}
		var committed, rolledBack int
		if err := readOnly.QueryRow(`SELECT (SELECT count(*) FROM photos WHERE id = 30001), (SELECT count(*) FROM photos WHERE id = 30002)`).Scan(&committed, &rolledBack); err != nil {
			return nil, err
		}
		return []int{committed, rolledBack}, nil
	case "/refused":
		var messages []string
		for _, attempt := range []struct {
			db  *sql.DB
			sql string
		}{
			{readOnly, `INSERT INTO photos(id, path) VALUES (40000, 'x')`},
			{catalog, `ATTACH DATABASE '/tmp/elsewhere.sqlite' AS elsewhere`},
			{catalog, `DETACH DATABASE curation`},
		} {
			_, err := attempt.db.Exec(attempt.sql)
			if err == nil {
				return nil, errors.New(attempt.sql + " succeeded")
			}
			messages = append(messages, err.Error())
		}
		return messages, nil
	}
	return nil, &wasmserver.Error{Code: "NotFound", Message: path}
}
