package hosted

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
