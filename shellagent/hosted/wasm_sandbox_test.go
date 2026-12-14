package hosted

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

var goExampleWasm struct {
	once sync.Once
	code []byte
	err  error
}

// goExampleModule builds wasmserver/example to a Wasm reactor once per test
// run.
func goExampleModule(t *testing.T) []byte {
	t.Helper()
	goExampleWasm.once.Do(func() {
		goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
		if _, err := os.Stat(goTool); err != nil {
			goTool = "go"
		}
		dir, err := os.MkdirTemp("", "dynapp-wasmserver-")
		if err != nil {
			goExampleWasm.err = err
			return
		}
		defer os.RemoveAll(dir)
		output := filepath.Join(dir, "server.wasm")
		command := exec.Command(goTool, "build", "-buildmode=c-shared", "-o", output, "./example")
		command.Dir = filepath.Join("..", "..", "wasmserver")
		command.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
		if out, err := command.CombinedOutput(); err != nil {
			goExampleWasm.err = fmt.Errorf("building the Go example: %v\n%s", err, out)
			return
		}
		goExampleWasm.code, goExampleWasm.err = os.ReadFile(output)
	})
	if goExampleWasm.err != nil {
		t.Fatal(goExampleWasm.err)
	}
	return goExampleWasm.code
}

func wasmTestSpec(t *testing.T, permissions ...map[string]any) *Spec {
	t.Helper()
	list := []any{}
	for _, p := range permissions {
		list = append(list, p)
	}
	spec, err := ParseSpec(map[string]any{
		"runtime":     "wasm",
		"entry":       "server.wasm",
		"provides":    []any{map[string]any{"api": "acme/items", "v": float64(1)}},
		"permissions": list,
		"config":      []any{map[string]any{"key": "greeting", "type": "string", "default": "hi", "label": "Greeting"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

func newTestWasmSandbox(t *testing.T, spec *Spec, code []byte) (*wasmSandbox, *hostAPI) {
	t.Helper()
	dir := t.TempDir()
	host := &hostAPI{spec: spec, dataDir: filepath.Join(dir, "data"), log: newServerLog(filepath.Join(dir, "server.log")),
		config: func() map[string]any { return map[string]any{"greeting": "hello"} }}
	built, err := newSandbox(spec, code, host, 0)
	if err != nil {
		t.Fatal(err)
	}
	sb := built.(*wasmSandbox)
	t.Cleanup(func() { sb.Close(); host.close(); host.log.Close() })
	return sb, host
}

func wasmHandle(t *testing.T, sb sandbox, method, path, sub string, body *string) map[string]any {
	t.Helper()
	request := map[string]any{"method": method, "path": path, "query": map[string]string{"q": "x"}, "headers": map[string]string{"content-type": "application/json"},
		"body": body, "bodyBase64": nil}
	raw, err := sb.Call("handle", map[string]any{"req": request, "ctx": map[string]any{"user": map[string]any{"sub": sub}, "api": "acme/items", "requestId": "r1"}})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	var response map[string]any
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatalf("%s: %s", path, raw)
	}
	return response
}

func logText(host *hostAPI) string {
	var lines []string
	entries, _ := host.log.Since(0, 1000)
	for _, entry := range entries {
		lines = append(lines, entry.Level+" "+entry.Message)
	}
	return strings.Join(lines, "\n")
}

func TestWasmSandboxGoServer(t *testing.T) {
	code := goExampleModule(t)
	sb, host := newTestWasmSandbox(t, wasmTestSpec(t, perm(PermStore), perm(PermBlobs, "quotaMB", float64(1))), code)
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	if !sb.Alive() || sb.MemoryBytes() <= 0 {
		t.Fatalf("alive %v memory %d", sb.Alive(), sb.MemoryBytes())
	}
	raw, err := sb.Call("check", map[string]any{})
	if err != nil || string(raw) != `{"assistant":true,"handle":true}` {
		t.Fatalf("check %s %v", raw, err)
	}
	if _, err := sb.Call("hook", map[string]any{"name": "onStart", "ctx": map[string]any{"storeId": "acme/items-server"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logText(host), "info example started for acme/items-server") {
		t.Fatalf("log: %s", logText(host))
	}

	// Package state survives between calls.
	first := wasmHandle(t, sb, "GET", "/v1/hello", "u1", nil)
	second := wasmHandle(t, sb, "GET", "/v1/hello", "u1", nil)
	if first["json"].(map[string]any)["calls"] != float64(1) || second["json"].(map[string]any)["calls"] != float64(2) ||
		second["json"].(map[string]any)["hello"] != "u1" || second["json"].(map[string]any)["query"] != "x" || second["json"].(map[string]any)["now"] != true {
		t.Fatalf("%v %v", first, second)
	}

	// Database, per user.
	for _, text := range []string{"beta", "alpha"} {
		body := fmt.Sprintf(`{"text":%q}`, text)
		if created := wasmHandle(t, sb, "POST", "/v1/items", "u1", &body); created["status"] != float64(201) {
			t.Fatalf("create %v", created)
		}
	}
	other := `{"text":"other user"}`
	wasmHandle(t, sb, "POST", "/v1/items", "u2", &other)
	listed := wasmHandle(t, sb, "GET", "/v1/items", "u1", nil)
	items := listed["json"].(map[string]any)["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["text"] != "alpha" {
		t.Fatalf("items %v", listed)
	}
	bad := `not json`
	if response := wasmHandle(t, sb, "POST", "/v1/items", "u1", &bad); response["status"] != float64(400) {
		t.Fatalf("bad body %v", response)
	}

	// Assistant tools.
	raw, err = sb.Call("assistant", map[string]any{})
	if err != nil || !strings.Contains(string(raw), `"name":"example"`) || !strings.Contains(string(raw), `"count_items"`) {
		t.Fatalf("assistant %s %v", raw, err)
	}
	raw, err = sb.Call("tool", map[string]any{"name": "count_items", "args": map[string]any{}, "ctx": map[string]any{"user": map[string]any{"sub": "u1"}}})
	if err != nil || string(raw) != `{"count":2,"user":"u1"}` {
		t.Fatalf("tool %s %v", raw, err)
	}
	var jsErr *JSError
	if _, err := sb.Call("tool", map[string]any{"name": "nope", "args": nil, "ctx": map[string]any{}}); !errors.As(err, &jsErr) || jsErr.Code != "UnknownTool" {
		t.Fatalf("unknown tool %v", err)
	}

	// Blobs round-trip binary data; the quota is enforced.
	raw, err = sb.Call("handle", map[string]any{"req": map[string]any{"method": "PUT", "path": "/v1/blobs/b1", "headers": map[string]string{"content-type": "image/png"},
		"bodyBase64": base64.StdEncoding.EncodeToString([]byte{0, 1, 2, 255})}, "ctx": map[string]any{"user": map[string]any{"sub": "u1"}}})
	if err != nil || !strings.Contains(string(raw), `"size":4`) {
		t.Fatalf("blob put %s %v", raw, err)
	}
	got := wasmHandle(t, sb, "GET", "/v1/blobs/b1", "u1", nil)
	if got["bodyBase64"] != base64.StdEncoding.EncodeToString([]byte{0, 1, 2, 255}) || got["headers"].(map[string]any)["Content-Type"] != "image/png" {
		t.Fatalf("blob get %v", got)
	}
	big := strings.Repeat("A", 2<<20)
	_, err = sb.Call("handle", map[string]any{"req": map[string]any{"method": "PUT", "path": "/v1/blobs/big", "bodyBase64": big}, "ctx": map[string]any{"user": map[string]any{"sub": "u1"}}})
	if !errors.As(err, &jsErr) || jsErr.Code != "QuotaExceeded" {
		t.Fatalf("quota %v", err)
	}

	// Config, stdout and coded errors; none of them restart the runtime.
	if config := wasmHandle(t, sb, "GET", "/v1/config", "u1", nil); config["json"].(map[string]any)["greeting"] != "hello" {
		t.Fatalf("config %v", config)
	}
	if printed := wasmHandle(t, sb, "GET", "/v1/print", "u1", nil); printed["body"] != "ok" || !strings.Contains(logText(host), "info printed to stdout") {
		t.Fatalf("print %v %s", printed, logText(host))
	}
	if _, err := sb.Call("handle", map[string]any{"req": map[string]any{"path": "/v1/fail"}, "ctx": map[string]any{}}); !errors.As(err, &jsErr) || jsErr.Code != "Teapot" || jsErr.Message != "deliberate failure" {
		t.Fatalf("fail %v", err)
	}
	if _, err := sb.Call("handle", map[string]any{"req": map[string]any{"path": "/v1/panic"}, "ctx": map[string]any{}}); !errors.As(err, &jsErr) || jsErr.Code != "Panic" || !strings.Contains(jsErr.Stack, "goroutine") {
		t.Fatalf("panic %v", err)
	}
	if third := wasmHandle(t, sb, "GET", "/v1/hello", "u1", nil); third["json"].(map[string]any)["calls"] == float64(1) {
		t.Fatal("a coded error must not restart the runtime")
	}
}

func TestWasmSandboxTimeoutAndRestart(t *testing.T) {
	code := goExampleModule(t)
	sb, _ := newTestWasmSandbox(t, wasmTestSpec(t, perm(PermStore)), code)
	sb.budget = 300 * time.Millisecond
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	wasmHandle(t, sb, "GET", "/v1/hello", "u1", nil)
	started := time.Now()
	_, err := sb.Call("handle", map[string]any{"req": map[string]any{"path": "/v1/spin"}, "ctx": map[string]any{}})
	if !errors.Is(err, ErrCallTimeout) || time.Since(started) > 5*time.Second {
		t.Fatalf("spin %v after %v", err, time.Since(started))
	}
	if sb.Alive() {
		t.Fatal("a timeout tears the instance down")
	}
	if _, err := sb.Call("check", map[string]any{}); !errors.Is(err, errSandboxStopped) {
		t.Fatalf("call while stopped %v", err)
	}
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	if fresh := wasmHandle(t, sb, "GET", "/v1/hello", "u1", nil); fresh["json"].(map[string]any)["calls"] != float64(1) {
		t.Fatalf("a restarted instance starts fresh: %v", fresh)
	}
}

func TestWasmSandboxPermissionDenied(t *testing.T) {
	sb, _ := newTestWasmSandbox(t, wasmTestSpec(t), goExampleModule(t))
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Call("hook", map[string]any{"name": "onStart", "ctx": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	body := `{"text":"x"}`
	_, err := sb.Call("handle", map[string]any{"req": map[string]any{"method": "POST", "path": "/v1/items", "body": body}, "ctx": map[string]any{"user": map[string]any{"sub": "u1"}}})
	var jsErr *JSError
	if !errors.As(err, &jsErr) || jsErr.Code != "PermissionDenied" {
		t.Fatalf("store without permission %v", err)
	}
}

func TestWasmSandboxRejectsBadModules(t *testing.T) {
	var jsErr *JSError
	sb, _ := newTestWasmSandbox(t, wasmTestSpec(t), []byte("not wasm"))
	if err := sb.Start(); !errors.As(err, &jsErr) || jsErr.Code != "EvalError" || sb.Alive() {
		t.Fatalf("garbage %v", err)
	}
	// The smallest valid module: no exports.
	empty := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	sb, _ = newTestWasmSandbox(t, wasmTestSpec(t), empty)
	if err := sb.Start(); !errors.As(err, &jsErr) || !strings.Contains(jsErr.Message, "dynapp_call") {
		t.Fatalf("no export %v", err)
	}
	if _, err := newSandbox(testSpec(t), []byte{0xff, 0xfe}, &hostAPI{spec: &Spec{}}, 0); err == nil {
		t.Fatal("a JS entry must be UTF-8")
	}
}

func wasmManifest() map[string]any {
	manifest := notesManifest(
		map[string]any{"permission": "server.agent", "reason": "Lets an agent count items with tools.", "providers": []any{"claude"}},
	)
	block := manifest["server"].(map[string]any)
	block["runtime"] = "wasm"
	block["entry"] = "server.wasm"
	return manifest
}

func TestManagerInstallsAndServesWasmServer(t *testing.T) {
	code := goExampleModule(t)
	dyner := newFakeDyner(t, wasmManifest(), string(code))
	dyner.entry = "server.wasm"
	created := make(chan AssistantOptions, 1)
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) {
		o.CallBudget = 5 * time.Second
		o.AgentVersion = "9.9.9"
		o.AssistantFactory = func(options AssistantOptions) (http.Handler, io.Closer, error) {
			created <- options
			return http.NotFoundHandler(), io.NopCloser(nil), nil
		}
	})
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Status != StatusRunning {
		t.Fatalf("%+v", entry)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", entry.Port)
	if status, _, body := doRequest(t, "GET", base+"/health", "", "", nil); status != 200 || !strings.Contains(string(body), `"runtime":"wasm"`) ||
		!strings.Contains(string(body), `"agentVersion":"9.9.9"`) || !strings.Contains(string(body), `"wasmRuntime":true`) {
		t.Fatalf("health %d %s", status, body)
	}
	token := dyner.token(t, entry.InstanceID, "acme/notes", "u1")
	status, header, body := doRequest(t, "POST", base+"/v1/items", token, "application/json", []byte(`{"text":"from http"}`))
	if status != 201 || header.Get("Content-Type") != "application/json" {
		t.Fatalf("create %d %s", status, body)
	}
	status, _, body = doRequest(t, "GET", base+"/v1/items", token, "", nil)
	if status != 200 || !strings.Contains(string(body), `"text":"from http"`) {
		t.Fatalf("list %d %s", status, body)
	}
	status, _, body = doRequest(t, "PUT", base+"/v1/blobs/pic", token, "image/png", []byte{0x89, 'P', 'N', 'G'})
	if status != 200 {
		t.Fatalf("blob %d %s", status, body)
	}
	status, header, body = doRequest(t, "GET", base+"/v1/blobs/pic", token, "", nil)
	if status != 200 || string(body) != "\x89PNG" || header.Get("Content-Type") != "image/png" {
		t.Fatalf("blob get %d %q %v", status, body, header)
	}
	if status, _, _ = doRequest(t, "GET", base+"/v1/fail", token, "", nil); status != 500 {
		t.Fatalf("fail = %d", status)
	}
	options := <-created
	if options.Name != "example" || options.Instructions == "" {
		t.Fatalf("%+v", options)
	}
	identity := AssistantIdentity{Sub: "u1"}
	result, err := options.Runner.Call(context.Background(), identity, "count_items", json.RawMessage(`{}`))
	if err != nil || !strings.Contains(string(result), `"count":1`) {
		t.Fatalf("tool %s %v", result, err)
	}
	info, err := m.Status("acme/notes-server")
	if err != nil || info.MemoryBytes <= 0 {
		t.Fatalf("status %+v", info)
	}
}

// rustExampleModule builds wasmserver-rust's items example, or skips the
// test when cargo or the wasm32-wasip1 target is missing.
func rustExampleModule(t *testing.T) []byte {
	t.Helper()
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo is not installed")
	}
	crate := filepath.Join("..", "..", "wasmserver-rust")
	command := exec.Command(cargo, "build", "--release", "--target", "wasm32-wasip1", "--example", "items")
	command.Dir = crate
	if out, err := command.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "wasm32-wasip1") && strings.Contains(string(out), "target may not be installed") {
			t.Skip("the wasm32-wasip1 Rust target is not installed")
		}
		t.Fatalf("building the Rust example: %v\n%s", err, out)
	}
	code, err := os.ReadFile(filepath.Join(crate, "target", "wasm32-wasip1", "release", "examples", "items.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestWasmSandboxRustServer(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Rust crate")
	}
	code := rustExampleModule(t)
	sb, host := newTestWasmSandbox(t, wasmTestSpec(t, perm(PermStore)), code)
	sb.budget = 500 * time.Millisecond
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	raw, err := sb.Call("check", map[string]any{})
	if err != nil || string(raw) != `{"assistant":true,"handle":true}` {
		t.Fatalf("check %s %v", raw, err)
	}
	if _, err := sb.Call("hook", map[string]any{"name": "onStart", "ctx": map[string]any{"storeId": "acme/rust"}}); err != nil {
		t.Fatal(err)
	}
	wasmHandle(t, sb, "GET", "/v1/hello", "u1", nil)
	if hello := wasmHandle(t, sb, "GET", "/v1/hello", "u1", nil); hello["json"].(map[string]any)["calls"] != float64(2) || hello["json"].(map[string]any)["query"] != "x" {
		t.Fatalf("hello %v", hello)
	}
	body := `{"text":"from rust"}`
	if created := wasmHandle(t, sb, "POST", "/v1/items", "u1", &body); created["status"] != float64(201) {
		t.Fatalf("create %v", created)
	}
	if listed := wasmHandle(t, sb, "GET", "/v1/items", "u1", nil); !strings.Contains(fmt.Sprint(listed["json"]), "from rust") {
		t.Fatalf("list %v", listed)
	}
	raw, err = sb.Call("tool", map[string]any{"name": "count_items", "args": map[string]any{}, "ctx": map[string]any{"user": map[string]any{"sub": "u1"}}})
	if err != nil || string(raw) != `{"count":1,"user":"u1"}` {
		t.Fatalf("tool %s %v", raw, err)
	}
	var jsErr *JSError
	if _, err := sb.Call("handle", map[string]any{"req": map[string]any{"path": "/v1/fail"}, "ctx": map[string]any{}}); !errors.As(err, &jsErr) || jsErr.Code != "Teapot" {
		t.Fatalf("fail %v", err)
	}
	if printed := wasmHandle(t, sb, "GET", "/v1/print", "u1", nil); printed["body"] != "ok" || !strings.Contains(logText(host), "printed to stdout") {
		t.Fatalf("print %v %s", printed, logText(host))
	}
	if _, err := sb.Call("handle", map[string]any{"req": map[string]any{"path": "/v1/spin"}, "ctx": map[string]any{}}); !errors.Is(err, ErrCallTimeout) {
		t.Fatalf("spin %v", err)
	}
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	if fresh := wasmHandle(t, sb, "GET", "/v1/hello", "u1", nil); fresh["json"].(map[string]any)["calls"] != float64(1) {
		t.Fatalf("fresh %v", fresh)
	}
}
