package sqldriver

import (
	"bytes"
	"database/sql/driver"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"math/bits"
	"strconv"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/amitbet/dynapp-agent/wasmserver/internal/rowframe"
)

// read takes a page as a row frame, or as JSON from a host that has none
// (such as a test's).
func (r *rows) read(data []byte, raw json.RawMessage, first bool) error {
	if data == nil {
		return r.decode(raw, first)
	}
	frame, err := rowframe.Parse(data)
	if err != nil {
		return err
	}
	if first {
		r.columns, r.types, r.width = frame.Columns, frame.Types, len(frame.Columns)
	}
	if !frame.Fits(r.width) {
		return rowframe.ErrInvalid
	}
	r.cursor, r.pos = frame.Cursor, 0
	r.page = r.page[:0]
	if n := frame.Rows * r.width; cap(r.page) < n {
		r.page = make([]driver.Value, 0, n)
	}
	var cell rowframe.Cell
	for range frame.Rows * r.width {
		if err := frame.Next(&cell); err != nil {
			return err
		}
		var value driver.Value
		switch cell.Kind {
		case rowframe.Null:
		case rowframe.Int:
			value = cell.Int
		case rowframe.Float:
			value = cell.Float
		case rowframe.Text:
			value = string(cell.Bytes)
		case rowframe.Blob:
			value = bytes.Clone(cell.Bytes)
		case rowframe.Time:
			at, err := time.Parse(time.RFC3339Nano, string(cell.Bytes))
			if err != nil {
				return rowframe.ErrInvalid
			}
			value = at
		default:
			return rowframe.ErrInvalid
		}
		r.page = append(r.page, value)
	}
	return nil
}

// The host's typed pages are decoded by hand: encoding/json into []any
// would cost several allocations per value.

var errPage = errors.New("sqldriver: invalid db.query page")

type parser struct {
	b []byte
	i int
}

// decode reads {"columns":[…],"types":[…],"rows":[[…]…],"cursor":N}
// (first page) or {"rows":…,"cursor":N} (db.next).
func (r *rows) decode(raw []byte, first bool) error {
	p := parser{b: raw}
	r.cursor, r.pos = 0, 0
	r.page = r.page[:0]
	if !p.consume('{') {
		return errPage
	}
	if p.consume('}') {
		return nil
	}
	for {
		key, err := p.str()
		if err != nil || !p.consume(':') {
			return errPage
		}
		switch {
		case key == "columns" && first:
			if r.columns, err = p.strings(); err != nil {
				return err
			}
			r.width = len(r.columns)
		case key == "types" && first:
			if r.types, err = p.strings(); err != nil {
				return err
			}
		case key == "rows":
			if err := p.rows(r); err != nil {
				return err
			}
		case key == "cursor":
			value, err := p.value()
			if err != nil {
				return err
			}
			if value != nil {
				id, ok := value.(int64)
				if !ok {
					return errPage
				}
				r.cursor = id
			}
		default:
			if err := p.skip(); err != nil {
				return err
			}
		}
		if p.consume(',') {
			continue
		}
		if p.consume('}') {
			return nil
		}
		return errPage
	}
}

func (p *parser) ws() {
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *parser) consume(c byte) bool {
	p.ws()
	if p.i < len(p.b) && p.b[p.i] == c {
		p.i++
		return true
	}
	return false
}

func (p *parser) peek() byte {
	p.ws()
	if p.i < len(p.b) {
		return p.b[p.i]
	}
	return 0
}

func (p *parser) str() (string, error) {
	if !p.consume('"') {
		return "", errPage
	}
	start := p.i
	j := start + indexQuoteOrBackslash(p.b[start:])
	if j < start {
		return "", errPage
	}
	if p.b[j] == '\\' {
		return p.escaped(start - 1)
	}
	p.i = j + 1
	return string(p.b[start:j]), nil
}

// escaped decodes a string with escapes starting at the opening quote.
// It is hand-written: JSON text columns (escaped quotes throughout) made
// encoding/json the main cost of a page inside Wasm.
func (p *parser) escaped(open int) (string, error) {
	// The decoded string is at most as long as its encoding.
	end := open + 1
	for end < len(p.b) {
		k := indexQuoteOrBackslash(p.b[end:])
		if k < 0 {
			return "", errPage
		}
		end += k
		if p.b[end] == '"' {
			break
		}
		end += 2
	}
	out := make([]byte, 0, end-open)
	j := open + 1
	for j < len(p.b) {
		c := p.b[j]
		switch {
		case c == '"':
			p.i = j + 1
			return unsafe.String(unsafe.SliceData(out), len(out)), nil
		case c != '\\':
			k := indexQuoteOrBackslash(p.b[j:])
			if k < 0 {
				return "", errPage
			}
			out = append(out, p.b[j:j+k]...)
			j += k
			continue
		}
		if j+1 >= len(p.b) {
			return "", errPage
		}
		switch e := p.b[j+1]; e {
		case '"', '\\', '/':
			out = append(out, e)
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'u':
			r, ok := hex4(p.b, j+2)
			if !ok {
				return "", errPage
			}
			j += 6
			if utf16.IsSurrogate(r) {
				if low, ok := hex4(p.b, j+2); ok && j+1 < len(p.b) && p.b[j] == '\\' && p.b[j+1] == 'u' {
					if pair := utf16.DecodeRune(r, low); pair != utf8.RuneError {
						j += 6
						out = utf8.AppendRune(out, pair)
						continue
					}
				}
				r = utf8.RuneError
			}
			out = utf8.AppendRune(out, r)
			continue
		default:
			return "", errPage
		}
		j += 2
	}
	return "", errPage
}

func hex4(b []byte, at int) (rune, bool) {
	if at+4 > len(b) {
		return 0, false
	}
	var r rune
	for _, c := range b[at : at+4] {
		switch {
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c -= 'a' - 10
		case c >= 'A' && c <= 'F':
			c -= 'A' - 10
		default:
			return 0, false
		}
		r = r<<4 | rune(c)
	}
	return r, true
}

func (p *parser) strings() ([]string, error) {
	if !p.consume('[') {
		return nil, errPage
	}
	list := []string{}
	if p.consume(']') {
		return list, nil
	}
	for {
		s, err := p.str()
		if err != nil {
			return nil, err
		}
		list = append(list, s)
		if p.consume(',') {
			continue
		}
		if p.consume(']') {
			return list, nil
		}
		return nil, errPage
	}
}

func (p *parser) rows(r *rows) error {
	if !p.consume('[') {
		return errPage
	}
	if p.consume(']') {
		return nil
	}
	for {
		if !p.consume('[') {
			return errPage
		}
		n := 0
		if !p.consume(']') {
			for {
				value, err := p.value()
				if err != nil {
					return err
				}
				r.page = append(r.page, value)
				n++
				if p.consume(',') {
					continue
				}
				if p.consume(']') {
					break
				}
				return errPage
			}
		}
		if n != r.width {
			return errors.New("sqldriver: row width does not match the columns")
		}
		if p.consume(',') {
			continue
		}
		if p.consume(']') {
			return nil
		}
		return errPage
	}
}

// value reads null, a number, a string, {"b": base64} or {"t": time}.
func (p *parser) value() (driver.Value, error) {
	switch c := p.peek(); {
	case c == 'n':
		return nil, p.literal("null")
	case c == 't':
		return true, p.literal("true")
	case c == 'f':
		return false, p.literal("false")
	case c == '"':
		return p.str()
	case c == '-' || c >= '0' && c <= '9':
		return p.number()
	case c == '{':
		p.i++
		key, err := p.str()
		if err != nil || !p.consume(':') {
			return nil, errPage
		}
		text, err := p.str()
		if err != nil || !p.consume('}') {
			return nil, errPage
		}
		switch key {
		case "b":
			data := make([]byte, base64.StdEncoding.DecodedLen(len(text)))
			n, err := base64.StdEncoding.Decode(data, []byte(text))
			if err != nil {
				return nil, errPage
			}
			return data[:n], nil
		case "t":
			at, err := time.Parse(time.RFC3339Nano, text)
			if err != nil {
				return nil, errPage
			}
			return at, nil
		}
	}
	return nil, errPage
}

func (p *parser) literal(word string) error {
	if len(p.b)-p.i >= len(word) && string(p.b[p.i:p.i+len(word)]) == word {
		p.i += len(word)
		return nil
	}
	return errPage
}

func (p *parser) number() (driver.Value, error) {
	start, float := p.i, false
	for p.i < len(p.b) {
		c := p.b[p.i]
		if c == '.' || c == 'e' || c == 'E' {
			float = true
		} else if !(c >= '0' && c <= '9' || c == '-' || c == '+') {
			break
		}
		p.i++
	}
	digits := p.b[start:p.i]
	if !float && len(digits) > 0 && len(digits) < 19 {
		// Fast path: fits in int64 without overflow checks.
		negative := digits[0] == '-'
		if negative {
			digits = digits[1:]
		}
		var n int64
		for _, d := range digits {
			if d < '0' || d > '9' {
				return nil, errPage
			}
			n = n*10 + int64(d-'0')
		}
		if len(digits) == 0 {
			return nil, errPage
		}
		if negative {
			n = -n
		}
		return n, nil
	}
	text := string(p.b[start:p.i])
	if !float {
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, errPage
		}
		return n, nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil && !(errors.Is(err, strconv.ErrRange) && (math.IsInf(f, 0) || f == 0)) {
		return nil, errPage
	}
	return f, nil
}

// skip passes over any JSON value.
func (p *parser) skip() error {
	switch c := p.peek(); c {
	case '{', '[':
		closing := byte('}')
		if c == '[' {
			closing = ']'
		}
		p.i++
		if p.consume(closing) {
			return nil
		}
		for {
			if c == '{' {
				if _, err := p.str(); err != nil || !p.consume(':') {
					return errPage
				}
			}
			if err := p.skip(); err != nil {
				return err
			}
			if p.consume(',') {
				continue
			}
			if p.consume(closing) {
				return nil
			}
			return errPage
		}
	}
	_, err := p.value()
	return err
}

const (
	swarOnes  = 0x0101010101010101
	swarHighs = 0x8080808080808080
)

// indexQuoteOrBackslash returns the index of the first '"' or '\\' in b,
// or -1. It tests eight bytes per step: byte loops dominate decoding long
// text inside Wasm.
func indexQuoteOrBackslash(b []byte) int {
	i := 0
	for ; i+8 <= len(b); i += 8 {
		x := binary.LittleEndian.Uint64(b[i:])
		q := x ^ ('"' * swarOnes)
		s := x ^ ('\\' * swarOnes)
		found := ((q-swarOnes)&^q | (s-swarOnes)&^s) & swarHighs
		if found != 0 {
			return i + bits.TrailingZeros64(found)/8
		}
	}
	for ; i < len(b); i++ {
		if b[i] == '"' || b[i] == '\\' {
			return i
		}
	}
	return -1
}
