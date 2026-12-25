package wasmserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// handleWire dispatches one "handle" call and returns the decoded result.
func handleWire(t *testing.T, req map[string]any, ctx map[string]any) map[string]any {
	t.Helper()
	var envelope struct {
		OK     bool            `json:"ok"`
		Result map[string]any  `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	raw := Dispatch("handle", map[string]any{"req": req, "ctx": ctx})
	if err := json.Unmarshal(raw, &envelope); err != nil || !envelope.OK {
		t.Fatalf("handle failed: %s", raw)
	}
	return envelope.Result
}

func TestHTTPHandlerRequestAndResponse(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/items", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cookie, _ := r.Cookie("session")
		ctx := ContextFrom(r)
		w.Header().Set("Content-Type", "application/json")
		http.SetCookie(w, &http.Cookie{Name: "a", Value: "1"})
		http.SetCookie(w, &http.Cookie{Name: "b", Value: "2"})
		w.WriteHeader(http.StatusCreated)
		w.(http.Flusher).Flush()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"in": in, "tags": r.URL.Query()["tag"], "q": r.URL.Query().Get("q"), "cookie": cookie.Value,
			"user": ctx.User.Sub, "remote": r.RemoteAddr, "host": r.Host, "tls": r.TLS != nil,
			"uri": r.RequestURI, "agent": r.Header.Get("User-Agent"), "length": r.ContentLength,
		})
	})
	Serve(&Server{Handle: HTTPHandler(mux)})
	defer Serve(nil)

	body := `{"name":"x"}`
	result := handleWire(t, map[string]any{
		"method": "POST", "path": "/api/items", "query": map[string]any{"q": "1", "tag": "a"},
		"queryAll": map[string]any{"tag": []any{"a", "b"}},
		"headers":  map[string]any{"content-type": "application/json", "cookie": "session=abc; other=z", "user-agent": "test/1"},
		"body":     body, "remoteAddr": "192.0.2.1:5000", "scheme": "https", "host": "example.test",
	}, map[string]any{"user": map[string]any{"sub": "u1"}})

	if result["status"].(float64) != 201 {
		t.Fatalf("status %v", result)
	}
	headers := result["headers"].(map[string]any)
	cookies, _ := headers["Set-Cookie"].([]any)
	if len(cookies) != 2 || cookies[0] != "a=1" || cookies[1] != "b=2" || headers["Content-Type"] != "application/json" {
		t.Fatalf("headers %v", headers)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(result["body"].(string)), &out); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"q": "1", "cookie": "abc", "user": "u1", "remote": "192.0.2.1:5000", "host": "example.test",
		"tls": true, "agent": "test/1", "length": float64(len(body)), "uri": "/api/items?q=1&tag=a&tag=b"}
	for key, value := range want {
		if out[key] != value {
			t.Errorf("%s = %v, want %v", key, out[key], value)
		}
	}
	if tags := out["tags"].([]any); len(tags) != 2 || tags[1] != "b" || out["in"].(map[string]any)["name"] != "x" {
		t.Fatalf("body %v", out)
	}
}

func TestHTTPHandlerBinaryEmptyAndErrors(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0xff}
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("/sniff", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(png) })
	mux.HandleFunc("/empty", func(w http.ResponseWriter, r *http.Request) {})
	Serve(&Server{Handle: HTTPHandler(mux)})
	defer Serve(nil)

	encoded := base64.StdEncoding.EncodeToString(png)
	echo := handleWire(t, map[string]any{"method": "PUT", "path": "/echo", "bodyBase64": encoded}, nil)
	if echo["bodyBase64"] != encoded || echo["body"] != nil {
		t.Fatalf("binary echo %v", echo)
	}
	sniff := handleWire(t, map[string]any{"path": "/sniff"}, nil)
	if sniff["headers"].(map[string]any)["Content-Type"] != "image/png" || sniff["bodyBase64"] != encoded {
		t.Fatalf("sniffed %v", sniff)
	}
	empty := handleWire(t, map[string]any{"path": "/empty"}, nil)
	if empty["status"].(float64) != 200 || empty["body"] != nil || empty["bodyBase64"] != nil {
		t.Fatalf("empty %v", empty)
	}
	missing := handleWire(t, map[string]any{"path": "/nope"}, nil)
	if missing["status"].(float64) != 404 || !strings.Contains(missing["body"].(string), "not found") {
		t.Fatalf("404 %v", missing)
	}
}

type wrappedWriter struct{ http.ResponseWriter }

func (w wrappedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestServeFileAndBlobMarkers(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/file", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=60")
		ServeFile(wrappedWriter{w}, r, "/media/movie.mkv")
	})
	mux.HandleFunc("/blob", func(w http.ResponseWriter, r *http.Request) {
		if err := ServeBlob(w, r, "thumb-1", "image/jpeg"); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("/late", func(w http.ResponseWriter, r *http.Request) {
		_ = ServeBlob(w, r, "thumb-1", "")
		if _, err := w.Write([]byte("oops")); err == nil {
			t.Error("writing after ServeBlob must fail")
		}
	})
	Serve(&Server{Handle: HTTPHandler(mux)})
	defer Serve(nil)

	file := handleWire(t, map[string]any{"path": "/file"}, nil)
	if file["file"].(map[string]any)["path"] != "/media/movie.mkv" || file["body"] != nil || file["headers"].(map[string]any)["Cache-Control"] != "max-age=60" {
		t.Fatalf("file %v", file)
	}
	blob := handleWire(t, map[string]any{"path": "/blob"}, nil)
	if b := blob["blob"].(map[string]any); b["key"] != "thumb-1" || b["contentType"] != "image/jpeg" || blob["bodyBase64"] != nil {
		t.Fatalf("blob %v", blob)
	}
	if late := handleWire(t, map[string]any{"path": "/late"}, nil); late["blob"] == nil || late["body"] != nil {
		t.Fatalf("late %v", late)
	}
}

func TestServeFileAndBlobFallbacks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/note.txt", nil)
	r.Header.Set("Range", "bytes=2-4")
	w := httptest.NewRecorder()
	ServeFile(w, r, path)
	if w.Code != http.StatusPartialContent || w.Body.String() != "234" {
		t.Fatalf("fallback ServeFile %d %q", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	if err := ServeBlob(w, r, "k", ""); !errors.Is(err, ErrBlobNeedsHost) || w.Code != http.StatusInternalServerError {
		t.Fatalf("fallback ServeBlob %v %d", err, w.Code)
	}
}

func TestHTTPTransportRoundTrip(t *testing.T) {
	defer func() { TestHost = nil }()
	var seen NetRequest
	TestHost = func(op string, args []byte) []byte {
		if op != "net.request" {
			return []byte(`{"error":{"code":"Unexpected","message":"` + op + `"}}`)
		}
		seen = NetRequest{}
		_ = json.Unmarshal(args, &seen)
		switch seen.URL {
		case "https://api.example.com/json":
			return []byte(`{"result":{"status":200,"headers":{"content-type":"application/json","x-id":"7"},"body":"{\"ok\":true}"}}`)
		case "https://api.example.com/bin":
			return []byte(`{"result":{"status":201,"headers":{"content-type":"image/png"},"bodyBase64":"iVBO/w=="}}`)
		case "https://api.example.com/slow":
			return []byte(`{"error":{"code":"NetworkError","message":"Get \"https://api.example.com/slow\": context deadline exceeded"}}`)
		}
		return []byte(`{"error":{"code":"PermissionDenied","message":"the URL is not in server.net connect"}}`)
	}
	client := &http.Client{Transport: HTTPTransport}

	request, _ := http.NewRequest(http.MethodPost, "https://api.example.com/json", strings.NewReader(`{"a":1}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Add("Accept", "a")
	request.Header.Add("Accept", "b")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]bool
	if err := json.NewDecoder(response.Body).Decode(&decoded); err != nil || !decoded["ok"] || response.Header.Get("X-Id") != "7" {
		t.Fatalf("json response %v %v %v", decoded, err, response.Header)
	}
	response.Body.Close()
	if seen.Method != "POST" || seen.Body == nil || *seen.Body != `{"a":1}` || seen.Headers["Accept"] != "a, b" || seen.TimeoutMs != 0 {
		t.Fatalf("sent %+v", seen)
	}

	binary := []byte{0, 0xff, 0xfe}
	request, _ = http.NewRequest(http.MethodPut, "https://api.example.com/bin", strings.NewReader(string(binary)))
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(response.Body)
	if response.StatusCode != 201 || base64.StdEncoding.EncodeToString(data) != "iVBO/w==" || seen.BodyBase64 == nil || *seen.BodyBase64 != "AP/+" {
		t.Fatalf("binary %d %x %+v", response.StatusCode, data, seen)
	}

	timed := &http.Client{Transport: HTTPTransport, Timeout: 5 * time.Second}
	_, err = timed.Get("https://api.example.com/slow")
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout error %v", err)
	}
	if seen.TimeoutMs < 4000 || seen.TimeoutMs > 5000 {
		t.Fatalf("timeoutMs %d", seen.TimeoutMs)
	}

	_, err = client.Get("https://other.example.com/")
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != "PermissionDenied" {
		t.Fatalf("denied %v", err)
	}

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	request, _ = http.NewRequestWithContext(expired, http.MethodGet, "https://api.example.com/json", nil)
	if _, err := client.Do(request); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired context %v", err)
	}
	if _, err := client.Get("ftp://api.example.com/"); err == nil {
		t.Fatal("ftp accepted")
	}
}

func TestServeGuestFileChecked(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "thumb.jpg")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	modTime := time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC)
	_ = os.Chtimes(path, modTime, modTime)
	mux := http.NewServeMux()
	mux.HandleFunc("/thumb", func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Open(path)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		if err := ServeGuestFileChecked(w, r, "/data/thumb.jpg", f); err != nil {
			t.Error(err)
		}
	})
	Serve(&Server{Handle: HTTPHandler(mux)})
	defer Serve(nil)
	info, _ := os.Stat(path)
	file := handleWire(t, map[string]any{"path": "/thumb"}, nil)["file"].(map[string]any)
	if file["guestPath"] != "/data/thumb.jpg" || file["size"] != float64(10) || file["modTimeUnixNano"] == nil {
		t.Fatalf("file %v", file)
	}
	// The JSON number must carry the exact nanoseconds.
	raw := Dispatch("handle", map[string]any{"req": map[string]any{"path": "/thumb"}})
	if !strings.Contains(string(raw), `"modTimeUnixNano":`+strconv.FormatInt(info.ModTime().UnixNano(), 10)) {
		t.Fatalf("wire %s", raw)
	}

	// Outside HTTPHandler it serves the open file.
	f, _ := os.Open(path)
	defer f.Close()
	r := httptest.NewRequest(http.MethodGet, "/thumb", nil)
	r.Header.Set("Range", "bytes=1-3")
	w := httptest.NewRecorder()
	if err := ServeGuestFileChecked(w, r, "/data/thumb.jpg", f); err != nil || w.Code != http.StatusPartialContent || w.Body.String() != "123" {
		t.Fatalf("fallback %v %d %q", err, w.Code, w.Body.String())
	}
}
