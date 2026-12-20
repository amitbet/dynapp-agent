package sqldriver

import (
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"time"
)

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
	for j := start; j < len(p.b); j++ {
		switch p.b[j] {
		case '"':
			p.i = j + 1
			return string(p.b[start:j]), nil
		case '\\':
			return p.escaped(start - 1)
		}
	}
	return "", errPage
}

// escaped decodes a string with escapes starting at the opening quote.
func (p *parser) escaped(open int) (string, error) {
	j := open + 1
	for j < len(p.b) {
		switch p.b[j] {
		case '\\':
			j += 2
			continue
		case '"':
			var s string
			if err := json.Unmarshal(p.b[open:j+1], &s); err != nil {
				return "", errPage
			}
			p.i = j + 1
			return s, nil
		}
		j++
	}
	return "", errPage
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
