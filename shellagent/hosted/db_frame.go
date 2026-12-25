package hosted

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"
	"unicode/utf8"
)

// Row frames: the binaryReply of db.query and db.next with "raw": true.
// Decoding JSON rows was most of the time a Wasm guest spent on a query.
// All integers are little-endian:
//
//	u64 cursor (0: no rows remain)
//	u32 column count, then per column: name, declared type (str)
//	u32 row count, then the cells row by row
//
// A str is a u32 length and its bytes. A cell is a tag byte and its value.
// db.next frames have no column names: their column count is 0 and the
// cells follow the first frame's columns.
const (
	cellNull  = 0
	cellInt   = 1 // i64
	cellFloat = 2 // f64
	cellText  = 3 // str
	cellBlob  = 4 // str
	cellTime  = 5 // str, RFC 3339 (typed queries)
	cellFalse = 6 // no value (untyped queries)
	cellTrue  = 7 // no value (untyped queries)
)

func appendFrameString[T string | []byte](buf []byte, s T) []byte {
	return append(binary.LittleEndian.AppendUint32(buf, uint32(len(s))), s...)
}

// appendFrameHeader starts a frame. The row count that ends it is patched
// by endFrame.
func appendFrameHeader(buf []byte, columns, types []string) []byte {
	buf = binary.LittleEndian.AppendUint64(buf, 0)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(columns)))
	for i, column := range columns {
		buf = appendFrameString(buf, column)
		if types != nil {
			buf = appendFrameString(buf, types[i])
		} else {
			buf = appendFrameString(buf, "")
		}
	}
	return binary.LittleEndian.AppendUint32(buf, 0)
}

// appendTypedCell encodes a value as db.v2's typed form does, but keeps
// text that is not UTF-8.
func appendTypedCell(buf []byte, value any) []byte {
	switch v := value.(type) {
	case nil:
		return append(buf, cellNull)
	case int64:
		return binary.LittleEndian.AppendUint64(append(buf, cellInt), uint64(v))
	case float64:
		return binary.LittleEndian.AppendUint64(append(buf, cellFloat), math.Float64bits(v))
	case string:
		return appendFrameString(append(buf, cellText), v)
	case []byte:
		return appendFrameString(append(buf, cellBlob), v)
	case time.Time:
		return appendFrameString(append(buf, cellTime), v.Format(time.RFC3339Nano))
	case bool:
		if v {
			return appendTypedCell(buf, int64(1))
		}
		return appendTypedCell(buf, int64(0))
	}
	return appendFrameString(append(buf, cellText), fmt.Sprint(value))
}

// appendPlainCell encodes a value as the classic, untyped db.query does:
// BLOBs and times are text.
func appendPlainCell(buf []byte, value any) []byte {
	switch v := value.(type) {
	case string:
		if !utf8.ValidString(v) {
			value = string([]rune(v)) // U+FFFD per bad byte, as in JSON
		}
	case []byte:
		buf = append(buf, cellText)
		if utf8.Valid(v) {
			return appendFrameString(buf, v)
		}
		buf = binary.LittleEndian.AppendUint32(buf, uint32(base64.StdEncoding.EncodedLen(len(v))))
		return base64.StdEncoding.AppendEncode(buf, v)
	case bool:
		if v {
			return append(buf, cellTrue)
		}
		return append(buf, cellFalse)
	case time.Time:
		return appendFrameString(append(buf, cellText), v.UTC().Format(time.RFC3339Nano))
	}
	return appendTypedCell(buf, value)
}

// queryRaw is queryUntyped with a row frame for a result.
func queryRaw(ctx context.Context, conn *sql.Conn, statement string, args []any) (any, error) {
	rows, err := conn.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, dbError(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, dbError(err)
	}
	// The columns of the JSON objects: sorted, and of columns with the same
	// name the last. Guests that match names ignoring case depend on it.
	last := make(map[string]int, len(columns))
	for i, column := range columns {
		last[column] = i
	}
	names := slices.Sorted(maps.Keys(last))
	order := make([]int, len(names))
	for i, name := range names {
		order[i] = last[name]
	}
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	buf := appendFrameHeader(make([]byte, 0, 4096), names, nil)
	countAt, count := len(buf)-4, 0
	for rows.Next() {
		if count >= maxQueryRows {
			return nil, errTooManyRows()
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, dbError(err)
		}
		for _, i := range order {
			buf = appendPlainCell(buf, values[i])
		}
		clear(values)
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, dbError(err)
	}
	binary.LittleEndian.PutUint32(buf[countAt:], uint32(count))
	return binaryReply(buf), nil
}

func errTooManyRows() error {
	return &hostError{Code: "SQLiteError", Message: fmt.Sprintf("query returned more than %d rows; add a LIMIT", maxQueryRows)}
}
