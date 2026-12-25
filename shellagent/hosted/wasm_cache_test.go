package hosted

import (
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
)

// emptyFuncModule is a module with one exported function "f" of type () -> ().
var emptyFuncModule = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x04, 0x01, 0x60, 0x00, 0x00, // type: () -> ()
	0x03, 0x02, 0x01, 0x00, // func 0 has type 0
	0x07, 0x05, 0x01, 0x01, 'f', 0x00, 0x00, // export "f" = func 0
	0x0a, 0x04, 0x01, 0x02, 0x00, 0x0b, // body: no locals, end
}

func TestWasmCacheKeyFollowsTheLinkedWazero(t *testing.T) {
	build := func(replace *debug.Module) *debug.BuildInfo {
		return &debug.BuildInfo{Deps: []*debug.Module{{Path: wazeroModule, Version: "v1.12.1", Sum: "h1:upstream", Replace: replace}}}
	}
	upstream := wasmCacheKeyFor(build(nil))
	forkA := wasmCacheKeyFor(build(&debug.Module{Path: "github.com/example/wazero", Version: "v1.12.1-0.1-a", Sum: "h1:a"}))
	forkB := wasmCacheKeyFor(build(&debug.Module{Path: "github.com/example/wazero", Version: "v1.12.1-0.2-b", Sum: "h1:b"}))
	if upstream == "" || forkA == "" || forkB == "" {
		t.Fatal("versioned modules must produce a key")
	}
	if upstream == forkA || forkA == forkB {
		t.Fatal("a different linked wazero must change the key")
	}
	if wasmCacheKeyFor(build(&debug.Module{Path: "../wazero"})) != "" {
		t.Fatal("a directory replace must disable the disk cache")
	}
	if wasmCacheKeyFor(&debug.BuildInfo{}) != "" {
		t.Fatal("a build without wazero must disable the disk cache")
	}
}

func TestPrepareWasmCacheDirPrunesOtherCompilers(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, "old-compiler")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := prepareWasmCacheDir(root, "current", t.Logf)
	if dir != filepath.Join(root, "current") {
		t.Fatalf("dir = %q", dir)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale cache kept: %v", err)
	}
	if prepareWasmCacheDir("", "current", t.Logf) != "" || prepareWasmCacheDir(root, "", t.Logf) != "" {
		t.Fatal("an empty root or key must disable the disk cache")
	}
}

func TestWasmRuntimeWritesDiskCache(t *testing.T) {
	dir := t.TempDir()
	host := &hostAPI{wasmCache: newCompilationCache(dir, t.Logf)}
	defer host.wasmCache.Close(context.Background())
	ctx := context.Background()
	runtime := newWasmRuntime(host, sandboxMemoryLimit)
	defer runtime.Close(ctx)
	compiled, err := compileWasm(ctx, runtime, emptyFuncModule, "f", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = compiled.Close(ctx)
	var files int
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() {
			files++
		}
		return nil
	})
	if files == 0 {
		t.Fatal("compiled code was not written to the disk cache")
	}
}
