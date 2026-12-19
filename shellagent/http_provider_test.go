package shellagent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"nhooyr.io/websocket"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHTTPRequestBodyLimit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			t.Error(err)
		}
		_, _ = io.WriteString(w, strconv.FormatInt(n, 10))
	}))
	defer upstream.Close()
	for _, size := range []int{1024*1024 + 1, 10 * 1024 * 1024, 10*1024*1024 + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			result, err := (&Server{}).handleHTTPRPC(context.Background(), message{Method: "request", Args: []any{map[string]any{
				"url": upstream.URL, "method": "POST", "body": strings.Repeat("x", size), "connect": []string{upstream.URL + "/"},
			}}})
			if size > 10*1024*1024 {
				if err == nil || !strings.Contains(err.Error(), "10 MiB") {
					t.Fatalf("oversized request error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := result.(map[string]any)["text"]; got != strconv.Itoa(size) {
				t.Fatalf("received bytes = %v, want %d", got, size)
			}
		})
	}
}

func TestHTTPBinaryUploadOverPairedSocket(t *testing.T) {
	payload := []byte(strings.Repeat("\x00\xff\x80x", 10*1024*1024/4))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if string(data) != string(payload) {
			t.Error("binary upload corrupted")
		}
		_, _ = io.WriteString(w, strconv.Itoa(len(data)))
	}))
	defer upstream.Close()
	server := httptest.NewServer(newTestServer(t).Handler())
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	socket, hello := dialTestAgent(t, ctx, server, testDialOptions{Connect: map[string]any{"http": []any{upstream.URL + "/"}}})
	defer socket.Close(websocket.StatusNormalClosure, "")
	if hello["features"].(map[string]any)["httpBinaryBody"] != true {
		t.Fatal("binary HTTP feature missing")
	}
	if !sendBinary(socket, ctx, map[string]any{"type": "rpc", "id": "upload", "service": "http", "method": "request", "args": []any{map[string]any{"url": upstream.URL, "method": "POST"}}}, payload) {
		t.Fatal("send failed")
	}
	result := receive(t, ctx, socket)
	if result["type"] != "rpc-result" || result["result"].(map[string]any)["text"] != strconv.Itoa(len(payload)) {
		t.Fatalf("upload result = %v", result)
	}
}

func TestSlowHTTPDoesNotBlockPing(t *testing.T) {
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	server := httptest.NewServer(newTestServer(t).Handler())
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	socket, _ := dialTestAgent(t, ctx, server, testDialOptions{Connect: map[string]any{"http": []any{upstream.URL + "/"}}})
	defer socket.CloseNow()
	send(socket, ctx, map[string]any{"type": "rpc", "id": "slow", "service": "http", "method": "request", "args": []any{map[string]any{"url": upstream.URL}}})
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("request never started")
	}
	send(socket, ctx, map[string]any{"type": "ping", "id": "fast"})
	if reply := receive(t, ctx, socket); reply["type"] != "pong" || reply["id"] != "fast" {
		t.Fatal(reply)
	}
}

func TestHTTPRequestsRunConcurrentlyOverPairedSocket(t *testing.T) {
	const n = maxConcurrentHTTP
	var mu sync.Mutex
	inFlight, peak := 0, 0
	release := make(chan struct{})
	arrived := make(chan struct{}, n)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		arrived <- struct{}{}
		<-release
		mu.Lock()
		inFlight--
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	server := httptest.NewServer(newTestServer(t).Handler())
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	socket, _ := dialTestAgent(t, ctx, server, testDialOptions{Connect: map[string]any{"http": []any{upstream.URL + "/"}}})
	defer socket.CloseNow()
	for i := range n + 2 {
		send(socket, ctx, map[string]any{"type": "rpc", "id": "r" + strconv.Itoa(i), "service": "http", "method": "request", "args": []any{map[string]any{"url": upstream.URL}}})
	}
	for range n {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatalf("only some requests reached the server concurrently (peak %d of %d)", peak, n)
		}
	}
	close(release)
	for range n + 2 {
		if reply := receive(t, ctx, socket); reply["type"] != "rpc-result" {
			t.Fatal(reply)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if peak != n {
		t.Fatalf("peak concurrent HTTP requests = %d, want %d", peak, n)
	}
}

func TestIsIdempotentHTTPRequest(t *testing.T) {
	for _, tc := range []struct {
		rpc, method string
		want        bool
	}{
		{"request", "", true}, {"request", "get", true}, {"request", "HEAD", true}, {"request", "OPTIONS", true},
		{"request", "POST", false}, {"request", "PUT", false}, {"request", "DELETE", false}, {"download", "GET", false},
	} {
		request := message{Method: tc.rpc, Args: []any{map[string]any{"url": "http://x/", "method": tc.method}}}
		if got := isIdempotentHTTPRequest(request); got != tc.want {
			t.Errorf("%s %q = %v, want %v", tc.rpc, tc.method, got, tc.want)
		}
	}
}
