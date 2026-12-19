package hosted

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testSpec(t *testing.T, permissions ...map[string]any) *Spec {
	t.Helper()
	list := []any{}
	for _, p := range permissions {
		list = append(list, p)
	}
	spec, err := ParseSpec(map[string]any{
		"entry":       "server.js",
		"provides":    []any{map[string]any{"api": "acme/notes", "v": float64(1)}},
		"permissions": list,
		"config": []any{
			map[string]any{"key": "greeting", "type": "string", "default": "hi", "label": "Greeting"},
			map[string]any{"key": "token", "type": "secret", "label": "Token"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

func perm(name string, extra ...any) map[string]any {
	p := map[string]any{"permission": name, "reason": "A reason that is long enough for validation."}
	for i := 0; i+1 < len(extra); i += 2 {
		p[extra[i].(string)] = extra[i+1]
	}
	return p
}

func newTestSandbox(t *testing.T, spec *Spec, source string) *jsSandbox {
	t.Helper()
	dir := t.TempDir()
	host := &hostAPI{spec: spec, dataDir: filepath.Join(dir, "data"), log: newServerLog(filepath.Join(dir, "server.log")),
		config: func() map[string]any { return map[string]any{"greeting": "hello", "token": "s3cret"} }}
	sb := newJSSandbox("server.js", source, host)
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close(); host.close(); host.log.Close() })
	return sb
}

func callJSON(t *testing.T, sb *jsSandbox, kind string, input any) map[string]any {
	t.Helper()
	raw, err := sb.Call(kind, input)
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %s", kind, raw)
	}
	return out
}

func TestSandboxHandleAndHostBasics(t *testing.T) {
	sb := newTestSandbox(t, testSpec(t), `
globalThis.server = {
  handle(req, ctx) {
    console.log("handling", req.path, {n: 1});
    return { status: 201, json: { path: req.path, user: ctx.user.sub, cfg: host.config.get(), uuid: host.uuid().length,
      rnd: host.randomBase64(12).length, now: typeof host.now(), std: typeof std, os: typeof os, frozen: Object.isFrozen(host.db) } };
  },
};`)
	out := callJSON(t, sb, "handle", map[string]any{"req": map[string]any{"path": "/x"}, "ctx": map[string]any{"user": map[string]any{"sub": "u1"}}})
	js := out["json"].(map[string]any)
	if out["status"].(float64) != 201 || js["path"] != "/x" || js["user"] != "u1" || js["uuid"].(float64) != 36 || js["rnd"].(float64) != 16 ||
		js["now"] != "number" || js["std"] != "undefined" || js["os"] != "undefined" || js["frozen"] != true {
		t.Fatalf("%v", out)
	}
	if cfg := js["cfg"].(map[string]any); cfg["greeting"] != "hello" || cfg["token"] != "s3cret" {
		t.Fatalf("config %v", cfg)
	}
	entries, _ := sb.host.log.Since(0, 10)
	if len(entries) != 1 || entries[0].Message != `handling /x {"n":1}` || entries[0].Level != "info" {
		t.Fatalf("log %+v", entries)
	}
}

func TestSandboxPermissionDenied(t *testing.T) {
	sb := newTestSandbox(t, testSpec(t), `
function code(fn) { try { fn(); return "none"; } catch (e) { return e.code; } }
globalThis.server = { handle() { return {
  db: code(() => host.db.query("select 1")),
  blobs: code(() => host.blobs.usage()),
  secrets: code(() => host.secrets.scan("x")),
  net: code(() => host.net.request({ url: "https://example.com/" })),
}; } };`)
	out := callJSON(t, sb, "handle", map[string]any{})
	for _, key := range []string{"db", "blobs", "secrets", "net"} {
		if out[key] != "PermissionDenied" {
			t.Fatalf("%s = %v", key, out[key])
		}
	}
}

func TestSandboxDatabaseWithFTS5(t *testing.T) {
	sb := newTestSandbox(t, testSpec(t, perm(PermStore)), `
globalThis.server = { handle(req) {
  host.db.exec("create virtual table if not exists notes using fts5(body)");
  const r = host.db.exec("insert into notes(body) values (?), (?)", ["the quick brown fox", "lazy dog"]);
  host.db.exec("create table if not exists kv(k text primary key, v)");
  host.db.exec("insert or replace into kv values (:k, :v)", { k: "a", v: 42 });
  const hits = host.db.query("select body from notes where notes match ?", ["quick"]);
  const kv = host.db.query("select k, v from kv");
  let attach = "ok", vacuum = "ok", ext = "ok";
  try { host.db.exec("attach database ? as other", [req.other]); } catch (e) { attach = e.code; }
  try { host.db.exec("vacuum into ?", [req.other]); } catch (e) { vacuum = e.code; }
  try { host.db.query("select load_extension('x')"); } catch (e) { ext = e.code; }
  return { changes: r.changes, last: r.lastInsertRowid, hits, kv, attach, vacuum, ext };
} };`)
	other := filepath.Join(t.TempDir(), "escape.db")
	out := callJSON(t, sb, "handle", map[string]any{"req": map[string]any{"other": other}})
	hits := out["hits"].([]any)
	if out["changes"].(float64) != 2 || out["last"].(float64) != 2 || len(hits) != 1 || hits[0].(map[string]any)["body"] != "the quick brown fox" {
		t.Fatalf("%v", out)
	}
	if kv := out["kv"].([]any); len(kv) != 1 || kv[0].(map[string]any)["v"].(float64) != 42 {
		t.Fatalf("kv %v", out["kv"])
	}
	if out["attach"] != "SQLiteError" || out["vacuum"] != "SQLiteError" || out["ext"] != "SQLiteError" {
		t.Fatalf("escape hatches must fail: %v", out)
	}
}

func TestSandboxBlobsQuota(t *testing.T) {
	sb := newTestSandbox(t, testSpec(t, perm(PermBlobs, "quotaMB", float64(1))), `
globalThis.server = { handle(req) {
  const half = req.half;
  const a = host.blobs.put("a.bin", half, "image/png");
  const again = host.blobs.put("a.bin", half);          // replacing does not double count
  const b = host.blobs.put("b.bin", half);
  let full = "none";
  try { host.blobs.put("c.bin", half); } catch (e) { full = e.code; }
  let badKey = "none";
  try { host.blobs.put("../x", "AA=="); } catch (e) { badKey = e.code; }
  const got = host.blobs.get("a.bin");
  host.blobs.delete("b.bin");
  return { a, again, b, full, badKey, mime: got.mime, size: got.size, missing: host.blobs.get("nope"), usage: host.blobs.usage() };
} };`)
	half := strings.Repeat("A", (400<<10)/3*4) // ~400 KiB decoded
	out := callJSON(t, sb, "handle", map[string]any{"req": map[string]any{"half": half}})
	if out["full"] != "QuotaExceeded" || out["badKey"] != "InvalidArgument" || out["mime"] != "application/octet-stream" || out["missing"] != nil {
		t.Fatalf("%v", out)
	}
	usage := out["usage"].(map[string]any)
	if usage["quotaBytes"].(float64) != 1<<20 || usage["bytes"].(float64) != out["size"].(float64) {
		t.Fatalf("usage %v", usage)
	}
}

func TestSandboxTimeoutTearsDownAndRestarts(t *testing.T) {
	sb := newTestSandbox(t, testSpec(t), `
let calls = 0;
globalThis.server = { handle(req) { calls++; if (req.spin) { while (true) {} } return { calls }; } };`)
	sb.budget = 300 * time.Millisecond
	if out := callJSON(t, sb, "handle", map[string]any{"req": map[string]any{}}); out["calls"].(float64) != 1 {
		t.Fatal(out)
	}
	started := time.Now()
	_, err := sb.Call("handle", map[string]any{"req": map[string]any{"spin": true}})
	if !errors.Is(err, ErrCallTimeout) || time.Since(started) > 5*time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(started))
	}
	if sb.Alive() {
		t.Fatal("runtime must be torn down")
	}
	if _, err := sb.Call("handle", map[string]any{}); !errors.Is(err, errSandboxStopped) {
		t.Fatalf("call on a stopped sandbox = %v", err)
	}
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	if out := callJSON(t, sb, "handle", map[string]any{"req": map[string]any{}}); out["calls"].(float64) != 1 {
		t.Fatalf("a restart begins with fresh state: %v", out)
	}
}

func TestSandboxHostTimeDoesNotCountAgainstBudget(t *testing.T) {
	slow := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"pong":true}`))
	}))
	defer slow.Close()
	spec := testSpec(t, perm(PermNet, "connect", []any{slow.URL + "/api/"}))
	sb := newTestSandbox(t, spec, `
globalThis.server = { handle(req) {
  const r = host.net.request({ url: req.url + "/api/ping" });
  let blocked = "none";
  try { host.net.request({ url: req.url + "/other" }); } catch (e) { blocked = e.code; }
  return { status: r.status, body: JSON.parse(r.body), blocked };
} };`)
	sb.host.client = slow.Client()
	sb.budget = 250 * time.Millisecond
	out := callJSON(t, sb, "handle", map[string]any{"req": map[string]any{"url": slow.URL}})
	if out["status"].(float64) != 200 || out["body"].(map[string]any)["pong"] != true || out["blocked"] != "PermissionDenied" {
		t.Fatalf("%v", out)
	}
}

func TestSandboxErrorsAndAsync(t *testing.T) {
	sb := newTestSandbox(t, testSpec(t), `
globalThis.server = {
  handle(req) {
    if (req.mode === "throw") { const e = new Error("nope"); e.code = "Teapot"; throw e; }
    if (req.mode === "async") return (async () => ({ later: true }))();
    if (req.mode === "reject") return Promise.reject(new Error("rejected"));
    return null;
  },
  assistant: { name: "notes", instructions: "be brief", tools: {
    echo: { description: "Echo", inputSchema: { type: "object" }, run(args, ctx) { return { args, user: ctx.user.sub }; } },
    broken: { description: "no run" },
  } },
};`)
	_, err := sb.Call("handle", map[string]any{"req": map[string]any{"mode": "throw"}})
	var jsErr *JSError
	if !errors.As(err, &jsErr) || jsErr.Code != "Teapot" || jsErr.Message != "nope" {
		t.Fatalf("err = %#v", err)
	}
	if !sb.Alive() {
		t.Fatal("a JS exception must not tear down the runtime")
	}
	if out := callJSON(t, sb, "handle", map[string]any{"req": map[string]any{"mode": "async"}}); out["later"] != true {
		t.Fatal(out)
	}
	if _, err := sb.Call("handle", map[string]any{"req": map[string]any{"mode": "reject"}}); !errors.As(err, &jsErr) || jsErr.Message != "rejected" {
		t.Fatalf("reject err = %v", err)
	}
	// Awaited promises are freed once (by js_std_await); a double free
	// corrupts the heap and crashes a later call.
	for i := 0; i < 50; i++ {
		callJSON(t, sb, "handle", map[string]any{"req": map[string]any{"mode": "async"}})
		_, _ = sb.Call("handle", map[string]any{"req": map[string]any{"mode": "reject"}})
	}
	meta := callJSON(t, sb, "assistant", map[string]any{})
	if meta["name"] != "notes" || len(meta["tools"].([]any)) != 1 {
		t.Fatalf("assistant meta %v", meta)
	}
	out := callJSON(t, sb, "tool", map[string]any{"name": "echo", "args": map[string]any{"q": "x"}, "ctx": map[string]any{"user": map[string]any{"sub": "u9"}}})
	if out["user"] != "u9" || out["args"].(map[string]any)["q"] != "x" {
		t.Fatal(out)
	}
	if _, err := sb.Call("tool", map[string]any{"name": "toString", "args": nil, "ctx": nil}); !errors.As(err, &jsErr) || jsErr.Code != "UnknownTool" {
		t.Fatalf("unknown tool err = %v", err)
	}
}

func TestSandboxEvalErrorFailsStart(t *testing.T) {
	host := &hostAPI{spec: testSpec(t), dataDir: t.TempDir(), log: newServerLog("")}
	sb := newJSSandbox("server.js", "this is not javascript", host)
	var jsErr *JSError
	if err := sb.Start(); !errors.As(err, &jsErr) || jsErr.Code != "EvalError" {
		t.Fatalf("err = %v", err)
	}
	if sb.Alive() {
		t.Fatal("failed start must not leave a runtime")
	}
}

func TestWatchdogTimeoutMessage(t *testing.T) {
	for _, test := range []struct {
		budget, wall time.Duration
		want         string
	}{
		{10 * time.Millisecond, time.Minute, "execution limit of 10ms"},
		{time.Minute, 10 * time.Millisecond, "wall-clock limit of 10ms"},
	} {
		cancelled := make(chan struct{})
		watch := newWatchdog(func() { close(cancelled) })
		watch.start(test.budget, test.wall)
		select {
		case <-cancelled:
		case <-time.After(5 * time.Second):
			t.Fatal("watchdog did not fire")
		}
		err := watch.stop("hook", map[string]any{"name": "onTick"})
		if !errors.Is(err, ErrCallTimeout) || !strings.Contains(err.Error(), "watchdog timeout during onTick: "+test.want) {
			t.Fatalf("unexpected timeout: %v", err)
		}
	}
}
