package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/amitbet/dynapp-agent/wasmserver"
)

// flag decodes SQLite's 0/1, null included.
type flag string

func (f *flag) UnmarshalJSON(data []byte) error {
	if string(data) == `"refuse"` {
		return fmt.Errorf("refused")
	}
	*f = flag("<" + string(data) + ">")
	return nil
}

type label string

type plainRow struct {
	ID       int64  `json:"id"`
	S        string `json:"s"`
	N        *int64
	F        float64
	PF       *float64 `json:"pf,omitempty"`
	PS       *string  `json:"ps"`
	Label    label
	PL       *label
	Flag     flag
	PFlag    *flag
	Any      any
	Raw      json.RawMessage
	Bytes    []byte
	At       time.Time
	PAt      *time.Time
	OK       bool
	Small    int8
	U        uint32
	Num      json.Number
	F32      float32
	Skipped  string `json:"-"`
	hidden   string
	Unfilled string
}

type wrapped struct{ plainRow }
type quoted struct {
	ID int64 `json:"id,string"`
}
type narrow struct{ Small int8 }

// compareFrames runs queries with rows as frames (QueryInto, Query) and as
// JSON, and describes the first difference.
func compareFrames() (any, error) {
	queries := []string{
		`SELECT 1 AS id, 'text' AS s, 2 AS N, 1.5 AS F, 2.25 AS pf, 'p' AS ps, 'l' AS Label, 'pl' AS PL, 1 AS Flag, 0 AS PFlag, 7 AS "Any", 8 AS Raw, 'aGk=' AS Bytes`,
		`SELECT NULL AS id, NULL AS s, NULL AS N, NULL AS F, NULL AS pf, NULL AS ps, NULL AS Label, NULL AS PL, NULL AS Flag, NULL AS PFlag, NULL AS "Any", NULL AS Raw, NULL AS Bytes, NULL AS At, NULL AS PAt, NULL AS OK, NULL AS Small, NULL AS U, NULL AS Num, NULL AS F32`,
		`SELECT 3.0 AS id, 4.0 AS N, 5 AS F, 6 AS pf, 1.5 AS "Any", 'x' AS Raw, 9 AS U, 10 AS Num, 0.1 AS F32, 127 AS Small`,
		`SELECT 'quotes " \ ' || char(10) || char(0) || char(8232) || '<&>é😀' AS s, x'ff00fe' AS ps, x'6869' AS Label, x'' AS PL`,
		`SELECT CAST(x'41ff42fffe' AS TEXT) AS s`,
		`SELECT 9223372036854775807 AS id, -9223372036854775808 AS N, 1e300 AS F, -0.0 AS pf, 1e21 AS "Any", 123456789012345678 AS Raw`,
		`SELECT 1 AS id, 2 AS ID, 3 AS Id, 'a' AS S, 'b' AS s, 'extra' AS other`,
		`SELECT 1 AS id, 2 AS id, 'z' AS s, NULL AS s`,
		`SELECT a AS OK, b AS At, b AS PAt, b AS s, a AS "Any", a AS Flag FROM frames ORDER BY rowid`,
		`SELECT 1 AS id WHERE 0`,
		// Conversion errors.
		`SELECT 'x' AS id, 'kept' AS s`, `SELECT 1 AS s, 5 AS id`, `SELECT 1.5 AS id`, `SELECT 300 AS Small, 1 AS id`,
		`SELECT 1 AS OK`, `SELECT 'not a time' AS At`, `SELECT 'refuse' AS Flag`, `SELECT -1 AS U`, `SELECT 'x' AS Num`, `SELECT '!' AS Bytes`,
		`SELECT broken`,
	}
	for _, statement := range []string{`DROP TABLE IF EXISTS frames`, `CREATE TABLE frames(a BOOLEAN, b DATETIME)`,
		`INSERT INTO frames VALUES(1,'2024-05-06 07:08:09'),(0,'2024-05-06T07:08:09.123Z'),(NULL,NULL)`} {
		if _, err := wasmserver.DB.Exec(statement); err != nil {
			return nil, err
		}
	}
	compared := 0
	for _, query := range queries {
		for _, make := range []func() any{
			func() any { return new([]plainRow) }, func() any { return new([]map[string]any) }, func() any { return new([]wrapped) },
			func() any { return new([]quoted) }, func() any { return new([]narrow) }, func() any { return new([]*plainRow) }, func() any { return new(any) },
		} {
			frame, plain := make(), make()
			frameErr := wasmserver.DB.QueryInto(frame, query)
			plainErr := wasmserver.Call("db.query", map[string]any{"sql": query, "params": []any{}}, plain)
			if (frameErr == nil) != (plainErr == nil) || frameErr == nil && !reflect.DeepEqual(frame, plain) {
				a, _ := json.Marshal(frame)
				b, _ := json.Marshal(plain)
				return fmt.Sprintf("%s into %T:\nframe %s %v\njson  %s %v", query, frame, a, frameErr, b, plainErr), nil
			}
			compared++
		}
	}
	rows, err := wasmserver.DB.Query(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10000) SELECT i, 'row ' || i AS s FROM n`)
	if err != nil || len(rows) != 10000 || rows[9999]["i"] != 10000.0 || rows[9999]["s"] != "row 10000" {
		return fmt.Sprintf("10000 rows: %d %v", len(rows), err), nil
	}
	_, err = wasmserver.DB.Query(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10001) SELECT i FROM n`)
	if err == nil || !strings.Contains(err.Error(), "more than 10000 rows") {
		return fmt.Sprintf("10001 rows: %v", err), nil
	}
	return compared, nil
}
