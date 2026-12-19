package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"
)

type readStub struct {
	sandbox
	enter   chan<- bool
	release <-chan struct{}
}

func (b readStub) Close() {}
func (b readStub) Call(kind string, input any) (json.RawMessage, error) {
	isolated, _ := input.(map[string]any)["ctx"].(map[string]any)["isolated"].(bool)
	b.enter <- isolated
	if b.release != nil {
		<-b.release
	}
	return json.RawMessage(`{"status":200,"body":"ok"}`), nil
}

func TestParallelGETDispatch(t *testing.T) {
	h := &hostAPI{}
	h.work.ctx, h.work.cancel = context.WithCancel(context.Background())
	defer h.work.cancel()
	p, err := newReadPool(h, nil, []string{"/Items/*/Images/*"})
	if err != nil {
		t.Fatal(err)
	}
	enter := make(chan bool, 10)
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	s := &server{m: &Manager{}, host: h, reads: p, sandbox: readStub{enter: enter}}
	for i := 0; i < maxReadWorkers; i++ {
		w := <-p.idle
		w.sb = readStub{enter: enter, release: release}
		w.host = &hostAPI{}
		p.idle <- w
	}
	request := func(method, path string) <-chan int {
		done := make(chan int, 1)
		go func() {
			r := httptest.NewRequest(method, path, nil)
			rw := httptest.NewRecorder()
			s.serveCall(rw, r, nil, true)
			done <- rw.Code
		}()
		return done
	}
	expect := func(want bool) {
		t.Helper()
		select {
		case got := <-enter:
			if got != want {
				t.Fatalf("isolated=%v want %v", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("handler blocked")
		}
	}
	var running []<-chan int
	for _, method := range []string{"GET", "GET", "HEAD"} {
		running = append(running, request(method, "/Items/1/Images/Primary?tag=x"))
		expect(true)
	}
	if len(p.idle) != 0 {
		t.Fatal("expected all workers busy")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.call(ctx, s, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"POST", "/Items/1/Images/Primary"}, {"GET", "/Items/1"}, {"GET", "/Items/1/Images/Primary/Index"}, {"GET", "/Items//Images/Primary"}} {
		done := request(pair[0], pair[1])
		expect(false)
		if <-done != 200 {
			t.Fatal(pair)
		}
	}
	close(release)
	for _, done := range running {
		if <-done != 200 {
			t.Fatal("read failed")
		}
	}
	h.work.cancel()
	p.close()
	if _, err := p.call(context.Background(), s, nil); !errors.Is(err, errSandboxStopped) {
		t.Fatal(err)
	}
}

func TestParallelGETWasm(t *testing.T) {
	code := goExampleModule(t)
	sb, h := newTestWasmSandbox(t, wasmTestSpec(t, perm(PermStore)), code)
	h.wasmCache = wazero.NewCompilationCache()
	h.work.ctx, h.work.cancel = context.WithCancel(context.Background())
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Call("hook", map[string]any{"name": "onStart", "ctx": map[string]any{"storeId": "acme/items-server"}}); err != nil {
		t.Fatal(err)
	}
	p, err := newReadPool(h, code, []string{"/v1/hello"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { h.work.cancel(); p.close() }()
	s := &server{m: &Manager{}, host: h, sandbox: sb, reads: p}
	results := make(chan error, maxReadWorkers)
	for i := 0; i < maxReadWorkers; i++ {
		go func(id string) {
			raw, err := p.call(context.Background(), s, map[string]any{"req": map[string]any{"method": "GET", "path": "/v1/hello"}, "ctx": map[string]any{"user": map[string]any{"sub": id}}})
			if err == nil && !strings.Contains(string(raw), `"hello":"`+id+`"`) {
				err = fmt.Errorf("wrong worker reply %s", raw)
			}
			results <- err
		}(fmt.Sprintf("reader%d", i))
	}
	for i := 0; i < maxReadWorkers; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if got := wasmHandle(t, sb, "GET", "/v1/hello", "main", nil)["json"].(map[string]any)["calls"]; got != float64(1) {
		t.Fatalf("main state changed: %v", got)
	}
}
