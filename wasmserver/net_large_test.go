package wasmserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
)

func TestDecodeLargeNetResponse(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	binary := make([]byte, 700<<10)
	rng.Read(binary)
	var text strings.Builder
	pieces := []string{"plain ", "quote\" ", "back\\slash ", "<tag>&amp; ", "line\n\ttab ", "ünï ", "emoji 😀 ", "\u2028 ", "ctl\x01 ", "\"bodyBase64\":\"x\" "}
	for text.Len() < 600<<10 {
		text.WriteString(pieces[rng.Intn(len(pieces))])
	}
	encoded := base64.StdEncoding.EncodeToString(binary)
	body := text.String()
	headers := map[string]string{"Content-Type": "x", "Bodybase64": `"bodyBase64":"no"`, "X-Odd": "}{,]["}
	cases := map[string]any{
		"base64": map[string]any{"status": 200, "headers": headers, "body": nil, "bodyBase64": encoded},
		"text":   map[string]any{"bodyBase64": nil, "headers": headers, "body": body, "status": 201},
		"small":  map[string]any{"status": 204, "headers": headers, "body": "hi"},
	}
	for name, value := range cases {
		raw, _ := json.Marshal(value)
		var want, got NetResponse
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatal(err)
		}
		if err := decodeNetResponse(raw, &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wb, _ := want.Bytes()
		gb, _ := got.Bytes()
		if got.Status != want.Status || !bytes.Equal(wb, gb) || len(got.Headers) != len(want.Headers) {
			t.Fatalf("%s: status %d/%d body %d/%d bytes", name, got.Status, want.Status, len(gb), len(wb))
		}
		for k, v := range want.Headers {
			if got.Headers[k] != v {
				t.Fatalf("%s: header %s = %q, want %q", name, k, got.Headers[k], v)
			}
		}
		if (want.Body == nil) != (got.Body == nil) {
			t.Fatalf("%s: body presence differs", name)
		}
	}
}

func TestUnescapeLoneSurrogate(t *testing.T) {
	for _, in := range []string{`a\ud800b`, `\udc00`, `x\ud83d\ude00y`, `\u00e9\/\b\f`} {
		var want string
		if err := json.Unmarshal([]byte(`"`+in+`"`), &want); err != nil {
			t.Fatal(err)
		}
		got, err := unescapeJSONString([]byte(in))
		if err != nil || got != want {
			t.Fatalf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
}
