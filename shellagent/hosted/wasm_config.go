package hosted

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	esys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// Construction shared by both Wasm runtimes (wasmSandbox, the per-call
// reactor, and serviceSandbox, the long-running service): one runtime
// config, one compile-and-validate path and one module config, so
// filesystem mounts added for one runtime reach the other.

// wasmMount is a WASI filesystem mount: fs is visible to the guest at
// guestPath.
type wasmMount struct {
	fs        esys.FS
	guestPath string
}

// wasiMounts lists the mounts every Wasm runtime of this server gets: the
// server.files roots (wasi_mounts.go) and server.disk at /data
// (wasi_write.go). The service runtime
// appends its /dynapp device mount.
func (h *hostAPI) wasiMounts() []wasmMount {
	var mounts []wasmMount
	for _, mount := range h.guestMounts() {
		mounts = append(mounts, wasmMount{fs: mount.fs, guestPath: mount.guest})
	}
	return mounts
}

// wasmModuleConfig builds the module config for one instance: reactor
// start function, clocks, randomness, log writers and the WASI mounts
// (h.wasiMounts() followed by extra). Without mounts the guest has no
// filesystem, as before.
func wasmModuleConfig(h *hostAPI, stdout, stderr io.Writer, extra ...wasmMount) wazero.ModuleConfig {
	config := wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions("_initialize").
		WithSysWalltime().WithSysNanotime().WithSysNanosleep().
		WithRandSource(rand.Reader).
		WithStdout(stdout).WithStderr(stderr)
	var mounts []wasmMount
	if h != nil {
		mounts = append(mounts, h.wasiMounts()...)
	}
	mounts = append(mounts, extra...)
	if len(mounts) == 0 {
		return config
	}
	fsConfig := wazero.NewFSConfig()
	for _, mount := range mounts {
		fsConfig = fsConfig.(sysfs.FSConfig).WithSysFSMount(mount.fs, mount.guestPath)
	}
	return config.WithFSConfig(fsConfig)
}

// newWasmRuntime creates a wazero runtime with the agent's feature set,
// memoryLimit and the install's compilation cache.
func newWasmRuntime(host *hostAPI, memoryLimit int64) wazero.Runtime {
	config := wazero.NewRuntimeConfig().
		WithCoreFeatures(wasmCoreFeatures).
		WithMemoryLimitPages(uint32(memoryLimit / wasmPageSize)).
		WithCloseOnContextDone(true).
		// Without debug info wazero neither parses DWARF nor tracks source
		// offsets, which makes every memory access cheaper; traps report
		// function names but not source lines. wasmCodegenTag records
		// these settings for the on-disk cache.
		WithDebugInfoEnabled(false)
	// Share compiled code in memory only within this install. Each runtime
	// retains its own module, host imports, linear memory and watchdog.
	if h := host; h != nil {
		if h.parent != nil {
			h = h.parent
		}
		if h.wasmCache != nil {
			config = config.WithCompilationCache(h.wasmCache)
		}
	}
	return wazero.NewRuntimeWithConfig(context.Background(), config)
}

// instantiateWASI provides wasi_snapshot_preview1. A non-nil poll replaces
// poll_oneoff (the service runtime's doorbell-aware poll); everything else
// is wazero's implementation.
func instantiateWASI(ctx context.Context, runtime wazero.Runtime, poll api.GoModuleFunc) error {
	ctx = withNoSpaceListener(ctx) // quota failures reach the guest as ENOSPC
	if poll == nil {
		_, err := wasi_snapshot_preview1.Instantiate(ctx, runtime)
		return err
	}
	builder := runtime.NewHostModuleBuilder(wasi_snapshot_preview1.ModuleName)
	wasi_snapshot_preview1.NewFunctionExporter().ExportFunctions(builder)
	i32 := api.ValueTypeI32
	builder.NewFunctionBuilder().
		WithGoModuleFunction(poll, []api.ValueType{i32, i32, i32, i32}, []api.ValueType{i32}).
		WithParameterNames("in", "out", "nsubscriptions", "result.nevents").
		Export("poll_oneoff")
	_, err := builder.Instantiate(ctx)
	return err
}

// compileWasm compiles code in runtime and checks that it is a reactor
// exporting export and importing only DynApp and WASI functions. missing
// explains how to fix a module without export.
func compileWasm(ctx context.Context, runtime wazero.Runtime, code []byte, export, missing string) (wazero.CompiledModule, error) {
	compiled, err := runtime.CompileModule(withCompileWorkers(ctx), code)
	if err != nil {
		return nil, &JSError{Message: "the server code is not a valid WebAssembly module: " + err.Error(), Code: "EvalError"}
	}
	exports := compiled.ExportedFunctions()
	if _, ok := exports[export]; !ok {
		_ = compiled.Close(ctx)
		return nil, &JSError{Message: "the WebAssembly module does not export " + export + "; " + missing, Code: "EvalError"}
	}
	if _, hasStart := exports["_start"]; hasStart {
		if _, hasInit := exports["_initialize"]; !hasInit {
			_ = compiled.Close(ctx)
			return nil, &JSError{Message: "the WebAssembly module is a WASI command; build it as a reactor (Go: -buildmode=c-shared, Rust: crate-type cdylib)", Code: "EvalError"}
		}
	}
	for _, def := range compiled.ImportedFunctions() {
		module, field, _ := def.Import()
		if module != wasmHostModule && module != wasi_snapshot_preview1.ModuleName {
			_ = compiled.Close(ctx)
			return nil, &JSError{Message: fmt.Sprintf("the WebAssembly module imports %s.%s, which DynApp does not provide", module, field), Code: "EvalError"}
		}
	}
	return compiled, nil
}
