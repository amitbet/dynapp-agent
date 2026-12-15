package shellagent

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func gzipTestRequest(t *testing.T, contentType string, body []byte, accept []string) map[string]any {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", contentType)
		_, _ = response.Write(body)
	}))
	defer upstream.Close()
	result, err := (&Server{}).handleHTTPRPC(context.Background(), message{Method: "request", BinaryReply: true, AcceptEncoding: accept,
		Args: []any{map[string]any{"url": upstream.URL, "connect": []any{upstream.URL + "/"}}}})
	if err != nil {
		t.Fatal(err)
	}
	return result.(map[string]any)
}

func TestHTTPBinaryReplyGzipsLargeJSONWhenAccepted(t *testing.T) {
	body := []byte(`{"records":[` + strings.Repeat(`{"kind":"meal","calories":512,"protein":31.5},`, 400) + `{}]}`)
	got := gzipTestRequest(t, "application/json; charset=utf-8", body, []string{"gzip"})
	if got["bodyEncoding"] != "gzip" || got["bodyBytes"] != len(body) {
		t.Fatalf("result = %#v", got)
	}
	encoded := []byte(got[httpReplyBodyKey].(httpReplyBody))
	if len(encoded) >= len(body)/4 {
		t.Fatalf("compressed %d of %d bytes", len(encoded), len(body))
	}
	reader, err := gzip.NewReader(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	decoded, _ := io.ReadAll(reader)
	if !bytes.Equal(decoded, body) {
		t.Fatal("round trip changed the body")
	}
}

func TestHTTPBinaryReplyKeepsBodyWithoutGzip(t *testing.T) {
	large := bytes.Repeat([]byte("a"), 4096)
	cases := []struct {
		name, contentType string
		body              []byte
		accept            []string
	}{
		{"not accepted", "application/json", large, nil},
		{"small", "application/json", []byte(`{"ok":true}`), []string{"gzip"}},
		{"jpeg", "image/jpeg", large, []string{"gzip"}},
		{"incompressible", "application/octet-stream", randomishBytes(4096), []string{"gzip"}},
	}
	for _, tc := range cases {
		got := gzipTestRequest(t, tc.contentType, tc.body, tc.accept)
		if _, ok := got["bodyEncoding"]; ok {
			t.Fatalf("%s: unexpected encoding in %#v", tc.name, got)
		}
		if !bytes.Equal([]byte(got[httpReplyBodyKey].(httpReplyBody)), tc.body) {
			t.Fatalf("%s: body changed", tc.name)
		}
	}
}

func randomishBytes(n int) []byte {
	out := make([]byte, n)
	x := uint32(2463534242)
	for i := range out {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		out[i] = byte(x)
	}
	return out
}
