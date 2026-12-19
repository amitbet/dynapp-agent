package hosted

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

func TestRealtimeManifestBounds(t *testing.T) {
	parse := func(extra map[string]any) (*Spec, error) {
		block := validBlock()
		for key, value := range extra {
			block[key] = value
		}
		return ParseSpec(block)
	}
	spec, err := parse(nil)
	if err != nil || spec.Tick != nil || spec.MemoryMB != 0 || spec.MemoryBytes() != 128<<20 {
		t.Fatalf("defaults: %+v %v", spec, err)
	}
	for _, hz := range []any{float64(1), float64(30), float64(60)} {
		spec, err := parse(map[string]any{"tick": map[string]any{"hz": hz}})
		if err != nil || spec.Tick == nil || float64(spec.Tick.Hz) != hz.(float64) {
			t.Fatalf("hz %v: %+v %v", hz, spec, err)
		}
	}
	for _, tick := range []any{map[string]any{"hz": float64(0)}, map[string]any{"hz": float64(61)}, map[string]any{"hz": 2.5},
		map[string]any{"hz": "10"}, map[string]any{}, "10", float64(10)} {
		if _, err := parse(map[string]any{"tick": tick}); err == nil || !strings.Contains(err.Error(), "server.tick") {
			t.Fatalf("tick %v accepted: %v", tick, err)
		}
	}
	for _, mb := range []float64{128, 512, 1024} {
		spec, err := parse(map[string]any{"memoryMB": mb})
		if err != nil || spec.MemoryMB != int(mb) || spec.MemoryBytes() != int64(mb)<<20 {
			t.Fatalf("memoryMB %v: %+v %v", mb, spec, err)
		}
	}
	for _, mb := range []any{float64(127), float64(1025), float64(0), 256.5, "256"} {
		if _, err := parse(map[string]any{"memoryMB": mb}); err == nil || !strings.Contains(err.Error(), "server.memoryMB") {
			t.Fatalf("memoryMB %v accepted: %v", mb, err)
		}
	}
	// Raising the memory limit needs the owner's review; lowering it or
	// adding a tick does not.
	small, _ := parse(map[string]any{"memoryMB": float64(256)})
	large, _ := parse(map[string]any{"memoryMB": float64(512), "tick": map[string]any{"hz": float64(20)}})
	if small.covers(large) || !large.covers(small) {
		t.Fatal("memoryMB review rule")
	}
	ticking, _ := parse(map[string]any{"tick": map[string]any{"hz": float64(20)}})
	if !spec.covers(ticking) {
		t.Fatal("a tick needs no review")
	}
	data, _ := json.Marshal(large)
	if !strings.Contains(string(data), `"tick":{"hz":20}`) || !strings.Contains(string(data), `"memoryMB":512`) {
		t.Fatalf("json %s", data)
	}
}

func TestSandboxMemoryLimitFromManifest(t *testing.T) {
	spec := wasmTestSpec(t)
	spec.MemoryMB = 512
	sb, _ := newTestWasmSandbox(t, spec, goExampleModule(t))
	if sb.memoryLimit != 512<<20 {
		t.Fatalf("wasm limit %d", sb.memoryLimit)
	}
	jsSpec, err := ParseSpec(map[string]any{"entry": "server.js", "provides": []any{map[string]any{"api": "acme/items", "v": float64(1)}}, "memoryMB": float64(256)})
	if err != nil {
		t.Fatal(err)
	}
	built, err := newSandbox(jsSpec, []byte(`globalThis.server = { handle() { return { status: 200 }; } };`), &hostAPI{spec: jsSpec}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()
	if built.(*jsSandbox).memoryLimit != 256<<20 {
		t.Fatalf("js limit %d", built.(*jsSandbox).memoryLimit)
	}
	if err := built.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := built.Call("handle", map[string]any{"req": map[string]any{}, "ctx": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
}

// testdata/eh/eh.wasm is C++ built with wasi-sdk -fwasm-exceptions (see
// testdata/eh/build.sh): every call throws through four frames and catches.
func TestWasmExceptionHandling(t *testing.T) {
	code, err := os.ReadFile(filepath.Join("testdata", "eh", "eh.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	sb, _ := newTestWasmSandbox(t, wasmTestSpec(t), code)
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	for call, unwound := range []float64{4, 8} {
		raw, err := sb.Call("handle", map[string]any{"req": map[string]any{"path": "/"}})
		if err != nil {
			t.Fatalf("call %d: %v", call, err)
		}
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		caught, _ := result["caught"].(string)
		if !strings.HasPrefix(caught, "thrown from depth with input of ") || result["depth"] != float64(3) || result["unwound"] != unwound {
			t.Fatalf("call %d: %s", call, raw)
		}
	}
}

const tickSource = `
let ticks = 0, last = null, pause = false, slow = 0;
globalThis.server = {
  onTick(ctx) {
    ticks++; last = ctx;
    if (slow) { const end = Date.now() + slow; while (Date.now() < end) {} }
    return pause ? { pause: true } : null;
  },
  handle(req) {
    if (req.path === "/pause") pause = true;
    if (req.path === "/resume") pause = false;
    if (req.path === "/slow") slow = 45;
    return { json: { ticks, last } };
  },
};`

type tickState struct {
	Ticks int `json:"ticks"`
	Last  struct {
		StoreID string `json:"storeId"`
		Now     int64  `json:"now"`
		DtMs    int64  `json:"dtMs"`
		Tick    int64  `json:"tick"`
	} `json:"last"`
}

func TestServerTickRatePauseResume(t *testing.T) {
	manifest := notesManifest()
	manifest["server"].(map[string]any)["tick"] = map[string]any{"hz": float64(50)}
	dyner := newFakeDyner(t, manifest, tickSource)
	m := newTestManager(t, dyner, t.TempDir(), nil)
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", entry.Port)
	token := dyner.token(t, entry.InstanceID, "acme/notes", "u1")
	state := func(path string) tickState {
		t.Helper()
		_, _, body := doRequest(t, "GET", base+path, token, "", nil)
		var s tickState
		if err := json.Unmarshal(body, &s); err != nil {
			t.Fatalf("%s: %s", path, body)
		}
		return s
	}

	first := state("/state")
	time.Sleep(500 * time.Millisecond)
	running := state("/state")
	// 50 Hz for half a second is 25 ticks; allow for a slow test machine.
	if n := running.Ticks - first.Ticks; n < 10 || n > 30 {
		t.Fatalf("%d ticks in 500ms at 50 Hz", n)
	}
	if running.Last.StoreID != "acme/notes-server" || running.Last.Tick != int64(running.Ticks) || running.Last.DtMs < 5 || running.Last.DtMs > 200 ||
		time.Since(time.UnixMilli(running.Last.Now)) > 5*time.Second {
		t.Fatalf("tick ctx %+v", running)
	}

	// Paused, the guest sees one tick per request (each request wakes it
	// for a tick that pauses again), not 50 a second.
	state("/pause")
	time.Sleep(100 * time.Millisecond)
	before := state("/state")
	time.Sleep(500 * time.Millisecond)
	after := state("/state")
	if n := after.Ticks - before.Ticks; n > 2 {
		t.Fatalf("%d ticks while paused", n)
	}
	state("/resume")
	time.Sleep(400 * time.Millisecond)
	if resumed := state("/state"); resumed.Ticks-after.Ticks < 8 {
		t.Fatalf("only %d ticks after resuming", resumed.Ticks-after.Ticks)
	}

	// A guest slower than the tick interval has ticks dropped, not queued,
	// and the log says so.
	state("/slow")
	waitFor(t, func() bool {
		entries, _, _ := m.Logs("acme/notes-server", 0, 1000)
		for _, entry := range entries {
			if strings.Contains(entry.Message, "onTick is falling behind") {
				return true
			}
		}
		return false
	})
	slowStart := state("/state")
	time.Sleep(500 * time.Millisecond)
	if n := state("/state").Ticks - slowStart.Ticks; n > 13 {
		t.Fatalf("%d ticks in 500ms with a 45ms onTick: ticks were queued", n)
	}

	// Stopping ends the ticks; starting again begins a new count.
	if _, err := m.StopServer("acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartServer("acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if restarted := state("/state"); restarted.Ticks < 5 || restarted.Last.Tick != int64(restarted.Ticks) {
		t.Fatalf("after restart %+v", restarted)
	}
}

// A JavaScript server without onTick pauses on its first tick.
func TestServerTickWithoutHandlerPauses(t *testing.T) {
	sb := newTestSandbox(t, testSpec(t), `globalThis.server = { handle() { return {}; } };`)
	raw, err := sb.Call("hook", map[string]any{"name": "onTick", "ctx": map[string]any{"tick": 1}})
	if err != nil || string(raw) != `{"pause":true}` {
		t.Fatalf("%s %v", raw, err)
	}
	if raw, err := sb.Call("hook", map[string]any{"name": "onStart", "ctx": map[string]any{}}); err != nil || string(raw) != "null" {
		t.Fatalf("%s %v", raw, err)
	}
}

func TestRuntimeInfoAdvertisesRealtime(t *testing.T) {
	info := (&Manager{}).RuntimeInfo()
	for _, name := range []string{CapServerTick, CapWSBinary} {
		if !slices.Contains(info.Capabilities, name) {
			t.Fatalf("%s missing from %v", name, info.Capabilities)
		}
	}
}

const binaryWSSource = `
globalThis.server = {
  handle(req) {
    const ids = host.ws.list();
    if (req.path === "/many") return { json: { n: ids.length, failed: host.ws.sendMany(ids.concat(["gone"]), req.query.b ? { bytes: "AAEC/w==" } : { text: "all" }) } };
    if (req.path === "/bin") { for (const id of ids) host.ws.sendBinary(id, "3q2+7w=="); return { json: { n: ids.length } }; }
    if (req.path === "/bad") {
      const codes = [];
      for (const attempt of [() => host.ws.sendMany(ids, { bytes: "%%%" }), () => host.ws.sendBinary(ids[0], "%%%"),
        () => host.ws.sendMany(new Array(65).fill(ids[0]), { text: "x" })]) {
        try { attempt(); codes.push(null); } catch (error) { codes.push(error.code); }
      }
      return { json: { codes } };
    }
    return { json: {} };
  },
  websocket(event) {
    if (event.event === "open") return { accept: true, sendBinary: ["/w=="] };
    if (event.event === "message" && event.binary !== undefined) return { send: ["got " + event.binary], sendBinary: [event.binary] };
    if (event.event === "message") return { send: ["text " + event.text] };
    return null;
  },
};`

// Binary frames in and out, ws.sendBinary and ws.sendMany, on the public
// (server.http.websocket) and authenticated (server.websocket) listeners.
func TestWebSocketBinaryFramesAndSendMany(t *testing.T) {
	manifest := notesManifest(map[string]any{"permission": "server.http", "reason": "Lets clients on your network connect with their own accounts."})
	block := manifest["server"].(map[string]any)
	block["http"] = map[string]any{"websocket": []any{"/socket"}}
	block["websocket"] = []any{"/live"}
	block["requires"] = []any{"ws", "ws.binary"}
	dyner := newFakeDyner(t, manifest, binaryWSSource)
	m := newTestManager(t, dyner, t.TempDir(), nil)
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	token := dyner.token(t, entry.InstanceID, "acme/notes", "u1")
	public, err := websocketDial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/socket", entry.PublicPort), "")
	if err != nil {
		t.Fatal(err)
	}
	defer public.Close(websocket.StatusNormalClosure, "")
	authenticated, err := websocketDial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/live", entry.Port), token)
	if err != nil {
		t.Fatal(err)
	}
	defer authenticated.Close(websocket.StatusNormalClosure, "")
	read := func(conn *websocket.Conn, wantKind websocket.MessageType, want []byte) {
		t.Helper()
		kind, data, err := conn.Read(ctx)
		if err != nil || kind != wantKind || !bytes.Equal(data, want) {
			t.Fatalf("read %v %q %v, want %v %q", kind, data, err, wantKind, want)
		}
	}
	for _, conn := range []*websocket.Conn{public, authenticated} {
		// The open reply's sendBinary.
		read(conn, websocket.MessageBinary, []byte{0xff})
		if err := conn.Write(ctx, websocket.MessageBinary, []byte{0, 1, 2, 0xff}); err != nil {
			t.Fatal(err)
		}
		read(conn, websocket.MessageText, []byte("got AAEC/w=="))
		read(conn, websocket.MessageBinary, []byte{0, 1, 2, 0xff})
		if err := conn.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
			t.Fatal(err)
		}
		read(conn, websocket.MessageText, []byte("text hi"))
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", entry.PublicPort)
	if _, body := get(t, base+"/bin", nil); !strings.Contains(string(body), `"n":2`) {
		t.Fatalf("bin %s", body)
	}
	_, body := get(t, base+"/many", nil)
	if !strings.Contains(string(body), `"n":2`) || !strings.Contains(string(body), `"failed":["gone"]`) {
		t.Fatalf("sendMany text %s", body)
	}
	if _, body := get(t, base+"/many?b=1", nil); !strings.Contains(string(body), `"failed":["gone"]`) {
		t.Fatalf("sendMany bytes %s", body)
	}
	for _, conn := range []*websocket.Conn{public, authenticated} {
		read(conn, websocket.MessageBinary, []byte{0xde, 0xad, 0xbe, 0xef})
		read(conn, websocket.MessageText, []byte("all"))
		read(conn, websocket.MessageBinary, []byte{0, 1, 2, 0xff})
	}
	if _, body := get(t, base+"/bad", nil); !strings.Contains(string(body), `"codes":["InvalidArgument","InvalidArgument","InvalidArgument"]`) {
		t.Fatalf("bad %s", body)
	}
}

func websocketDial(ctx context.Context, url, token string) (*websocket.Conn, error) {
	options := &websocket.DialOptions{}
	if token != "" {
		options.HTTPHeader = http.Header{"Authorization": {"Bearer " + token}}
	}
	conn, _, err := websocket.Dial(ctx, url, options)
	return conn, err
}

func TestWebSocketFrameChecks(t *testing.T) {
	text, encoded, bad := "hi", "AAE=", "%%"
	if frame, err := newWSFrame(&text, nil); err != nil || frame.binary || string(frame.data) != "hi" || frame.kind() != websocket.MessageText {
		t.Fatal(frame, err)
	}
	if frame, err := newWSFrame(nil, &encoded); err != nil || !frame.binary || !bytes.Equal(frame.data, []byte{0, 1}) || frame.kind() != websocket.MessageBinary {
		t.Fatal(frame, err)
	}
	big := base64.StdEncoding.EncodeToString(make([]byte, maxWSFrame+1))
	invalidUTF8 := string([]byte{0xff})
	for _, c := range [][2]*string{{nil, nil}, {&text, &encoded}, {nil, &bad}, {nil, &big}, {&invalidUTF8, nil}} {
		if _, err := newWSFrame(c[0], c[1]); err == nil {
			t.Fatalf("accepted %v", c)
		}
	}
	// Budgets count raw (decoded) bytes.
	hub := newWSHub()
	connCtx, cancelConn := context.WithCancel(context.Background())
	defer cancelConn()
	conn := &wsConn{id: "a", send: make(chan wsFrame, wsSendQueue), ctx: connCtx, cancel: cancelConn, hub: hub}
	hub.conns["a"] = conn
	failed, err := hub.sendMany([]string{"a", "b"}, nil, &encoded)
	if err != nil || len(failed) != 1 || failed[0] != "b" || conn.queued.Load() != 2 || hub.queued.Load() != 2 {
		t.Fatal(failed, err, conn.queued.Load(), hub.queued.Load())
	}
}
