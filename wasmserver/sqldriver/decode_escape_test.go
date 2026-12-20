package sqldriver

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestEscapedMatchesEncodingJSON checks the hand-written unescaper against
// encoding/json.
func TestEscapedMatchesEncodingJSON(t *testing.T) {
	inputs := []string{
		`"a\"b"`, `"\\"`, `"\/\b\f\n\r\t"`, `"x\u00e9y"`, `"\u263a\ud83d\ude00z"`, `"\ud83d"`, `"\ude00x"`,
		`"\ud83dx"`, `"\ud83d\u0041"`, `"héllo \"quoted\" {\"k\":\"v\"}"`, `"` + strings.Repeat(`{\"camera\":\"x\"},`, 500) + `"`,
	}
	for _, input := range inputs {
		var want string
		if err := json.Unmarshal([]byte(input), &want); err != nil {
			t.Fatal(input, err)
		}
		p := parser{b: []byte(input + ",")}
		got, err := p.str()
		if err != nil || got != want || p.i != len(input) {
			t.Fatalf("%s: got %q (%v) at %d, want %q", input, got, err, p.i, want)
		}
	}
	for _, bad := range []string{`"\x"`, `"\u12"`, `"\u12g4"`, `"\`, `"abc\"`} {
		p := parser{b: []byte(bad)}
		if _, err := p.str(); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestIndexQuoteOrBackslash(t *testing.T) {
	alphabet := []byte("ab\"\\\x00\x80\xff\x22\x5c\x21\x5d")
	seed := uint32(7)
	for n := 0; n < 3000; n++ {
		b := make([]byte, n%40)
		for i := range b {
			seed = seed*1664525 + 1013904223
			b[i] = alphabet[seed>>24%uint32(len(alphabet))]
			if seed%3 == 0 {
				b[i] = 'x'
			}
		}
		want := -1
		for i, c := range b {
			if c == '"' || c == '\\' {
				want = i
				break
			}
		}
		if got := indexQuoteOrBackslash(b); got != want {
			t.Fatalf("%q: %d, want %d", b, got, want)
		}
	}
}
