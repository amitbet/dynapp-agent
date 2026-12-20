package sqldriver

import (
	"database/sql/driver"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// appendParams encodes args as a JSON array (positional) or object
// (named), in the db.v2 typed forms.
func appendParams(buf []byte, args []driver.NamedValue) ([]byte, error) {
	namedCount := 0
	for _, arg := range args {
		if arg.Name != "" {
			namedCount++
		}
	}
	if namedCount != 0 && namedCount != len(args) {
		return nil, errors.New("sqldriver: mixing named and positional parameters is not supported")
	}
	open, close := byte('['), byte(']')
	if namedCount > 0 {
		open, close = '{', '}'
	}
	buf = append(buf, open)
	for i, arg := range args {
		if i > 0 {
			buf = append(buf, ',')
		}
		if namedCount > 0 {
			buf = appendJSONString(buf, arg.Name)
			buf = append(buf, ':')
		}
		var err error
		if buf, err = appendValue(buf, arg.Value); err != nil {
			return nil, err
		}
	}
	return append(buf, close), nil
}

func appendValue(buf []byte, value driver.Value) ([]byte, error) {
	switch v := value.(type) {
	case nil:
		return append(buf, "null"...), nil
	case int64:
		return strconv.AppendInt(buf, v, 10), nil
	case float64:
		return appendTypedFloat(buf, v), nil
	case bool:
		return strconv.AppendBool(buf, v), nil
	case string:
		return appendJSONString(buf, v), nil
	case []byte:
		buf = append(buf, `{"b":"`...)
		buf = base64.StdEncoding.AppendEncode(buf, v)
		return append(buf, `"}`...), nil
	case time.Time:
		buf = append(buf, `{"t":"`...)
		buf = v.AppendFormat(buf, time.RFC3339Nano)
		return append(buf, `"}`...), nil
	}
	return nil, fmt.Errorf("sqldriver: unsupported parameter type %T", value)
}

// appendTypedFloat always writes a '.' or an exponent, so the host binds a
// REAL. Infinities are ±1e999; NaN is null (SQLite stores NaN as NULL).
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

// appendJSONString appends s as a JSON string; invalid UTF-8 becomes U+FFFD.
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
