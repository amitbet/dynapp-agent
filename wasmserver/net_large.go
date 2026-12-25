package wasmserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"unicode/utf16"
	"unicode/utf8"
)

// Large net.request replies (up to 16 MiB of body, base64 or escaped text
// in JSON) are decoded here instead of by encoding/json: in a Wasm guest a
// single json.Unmarshal of a multi-megabyte string runs for seconds without
// a host call, which can exceed the agent's execution budget on slow
// machines. The body is located with a byte scan and decoded in chunks,
// yielding between them; only the small remainder goes through
// encoding/json.

const (
	largeNetReply = 256 << 10
	decodeChunk   = 1 << 20 // multiple of 4, for base64
)

var errBadReply = errors.New("invalid net.request reply")

func decodeNetResponse(raw []byte, out *NetResponse) error {
	if len(raw) < largeNetReply {
		return json.Unmarshal(raw, out)
	}
	rest, key, span, err := cutBody(raw)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(rest, out); err != nil {
		return err
	}
	switch key {
	case "bodyBase64":
		decoded, err := decodeBase64Chunked(span)
		if err != nil {
			return err
		}
		// Bytes decodes BodyBase64 again; keep the decoded bytes instead.
		out.BodyBase64, out.decoded = nil, decoded
	case "body":
		text, err := unescapeJSONString(span)
		if err != nil {
			return err
		}
		out.Body = &text
	}
	return nil
}

// cutBody returns the reply object with its body string value replaced by
// "" (or the reply unchanged if it has none), the body's key and the raw
// bytes between the body's quotes.
func cutBody(raw []byte) (rest []byte, key string, span []byte, err error) {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return nil, "", nil, errBadReply
	}
	i++
	for {
		i = skipSpace(raw, i)
		if i < len(raw) && raw[i] == '}' {
			return raw, "", nil, nil
		}
		if i >= len(raw) || raw[i] != '"' {
			return nil, "", nil, errBadReply
		}
		end := stringEnd(raw, i)
		if end < 0 {
			return nil, "", nil, errBadReply
		}
		name := string(raw[i+1 : end])
		i = skipSpace(raw, end+1)
		if i >= len(raw) || raw[i] != ':' {
			return nil, "", nil, errBadReply
		}
		i = skipSpace(raw, i+1)
		if (name == "body" || name == "bodyBase64") && i < len(raw) && raw[i] == '"' {
			end = stringEnd(raw, i)
			if end < 0 {
				return nil, "", nil, errBadReply
			}
			rest = make([]byte, 0, len(raw)-(end-i)+2)
			rest = append(rest, raw[:i+1]...)
			rest = append(rest, raw[end:]...)
			return rest, name, raw[i+1 : end], nil
		}
		if i = valueEnd(raw, i); i < 0 {
			return nil, "", nil, errBadReply
		}
		i = skipSpace(raw, i)
		if i < len(raw) && raw[i] == ',' {
			i++
		}
	}
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\r' || b[i] == '\t') {
		i++
	}
	return i
}

// stringEnd returns the index of the quote closing the string that opens
// at b[start], or -1.
func stringEnd(b []byte, start int) int {
	i := start + 1
	for scanned := 0; ; {
		j := bytes.IndexByte(b[i:], '"')
		if j < 0 {
			return -1
		}
		i += j
		backslashes := 0
		for k := i - 1; k > start && b[k] == '\\'; k-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			return i
		}
		i++
		if scanned += j; scanned > decodeChunk {
			scanned = 0
			Yield()
		}
	}
}

// valueEnd returns the index just past the JSON value at b[i], or -1.
func valueEnd(b []byte, i int) int {
	depth := 0
	for i < len(b) {
		switch c := b[i]; c {
		case '"':
			end := stringEnd(b, i)
			if end < 0 {
				return -1
			}
			i = end + 1
		case '{', '[':
			depth++
			i++
		case '}', ']':
			if depth == 0 {
				return i
			}
			depth--
			i++
		case ',':
			if depth == 0 {
				return i
			}
			i++
		default:
			i++
		}
		if depth == 0 && i < len(b) && (b[i] == ',' || b[i] == '}') {
			return i
		}
	}
	return -1
}

func decodeBase64Chunked(src []byte) ([]byte, error) {
	out := make([]byte, base64.StdEncoding.DecodedLen(len(src)))
	n := 0
	for len(src) > 0 {
		chunk := src[:min(len(src), decodeChunk)]
		written, err := base64.StdEncoding.Decode(out[n:], chunk)
		if err != nil {
			return nil, err
		}
		n += written
		src = src[len(chunk):]
		Yield()
	}
	return out[:n], nil
}

// unescapeJSONString decodes the contents of a JSON string literal.
func unescapeJSONString(src []byte) (string, error) {
	if bytes.IndexByte(src, '\\') < 0 {
		return string(src), nil
	}
	out := make([]byte, 0, len(src))
	next := decodeChunk
	for i := 0; i < len(src); {
		if i > next {
			next = i + decodeChunk
			Yield()
		}
		j := bytes.IndexByte(src[i:], '\\')
		if j < 0 {
			out = append(out, src[i:]...)
			break
		}
		out = append(out, src[i:i+j]...)
		i += j
		if i+1 >= len(src) {
			return "", errBadReply
		}
		switch c := src[i+1]; c {
		case '"', '\\', '/':
			out = append(out, c)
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
			r, ok := hex4(src, i+2)
			if !ok {
				return "", errBadReply
			}
			i += 6
			if utf16.IsSurrogate(r) {
				if r2, ok := hex4(src, i+2); ok && i+1 < len(src) && src[i] == '\\' && src[i+1] == 'u' {
					if pair := utf16.DecodeRune(r, r2); pair != utf8.RuneError {
						out = utf8.AppendRune(out, pair)
						i += 6
						continue
					}
				}
				r = utf8.RuneError
			}
			out = utf8.AppendRune(out, r)
			continue
		default:
			return "", errBadReply
		}
		i += 2
	}
	return string(out), nil
}

func hex4(b []byte, i int) (rune, bool) {
	if i+4 > len(b) {
		return 0, false
	}
	var r rune
	for _, c := range b[i : i+4] {
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return r, true
}
