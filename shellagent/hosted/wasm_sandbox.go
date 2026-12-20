package hosted

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// Wasm server ABI v1 (docs/hosted-servers.md, "Wasm servers").
//
// The module is a WASI preview 1 reactor: it exports `_initialize` (run once
// per instance) and `dynapp_call()`. It imports, from module "dynapp":
//
//	input_len() -> i32               length of the current call's input
//	input_read(ptr)                  copy the input to ptr
//	output_write(ptr, len)           set the call's reply
//	host_call(op, opLen, args, argsLen) -> i32
//	                                 run host API op with JSON args; returns
//	                                 the reply length
//	host_reply(ptr)                  copy the last host_call reply to ptr
//
// The input is {"kind": ..., "input": ...}, the same kinds the JavaScript
// prelude dispatches. The reply is the envelope decodeEnvelope reads. Host
// replies are {"result": ...} or {"error": {"code", "message"}} from
// hostAPI.dispatch. The guest never exports an allocator: it asks for the
// length, allocates in its own heap, and asks the host to copy.
const (
	wasmHostModule   = "dynapp"
	wasmCallExport   = "dynapp_call"
	wasmPageSize     = 65536
	maxWasmOpLength  = 128
	maxWasmLogLine   = 4096
	maxWasmArgLength = maxSandboxMemoryMB << 20
)

// wasmCoreFeatures is the WebAssembly 2.0 feature set plus exception
// handling (the standard exnref encoding), so C++ built with
// -fwasm-exceptions runs. wazero v1.12.0's compiler corrupts locals across
// try_table (fixed upstream in tetratelabs/wazero#2504, after the release);
// go.mod pins a main-branch commit that has the fix.
const wasmCoreFeatures = api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling

// wasmSandbox runs one server's WebAssembly module with wazero. The runtime
// and compiled module live until Close; an instance is rebuilt after a
// timeout or crash.
type wasmSandbox struct {
	mu        sync.Mutex
	code      []byte
	host      *hostAPI
	budget    time.Duration
	wallLimit time.Duration
	// memoryLimit caps the linear memory in bytes (server.memoryMB).
	memoryLimit int64

	runtime  wazero.Runtime
	compiled wazero.CompiledModule

	module  api.Module
	call    api.Function
	cancel  context.CancelFunc
	callCtx context.Context
	watch   *watchdog

	// Per-call buffers, touched only while mu is held by the running call.
	input     []byte
	reply     []byte
	output    []byte
	outputSet bool

	stdout, stderr *wasmLogWriter
}

func newWasmSandbox(code []byte, host *hostAPI) *wasmSandbox {
	sb := &wasmSandbox{code: code, host: host, budget: defaultCallBudget, wallLimit: defaultCallWallLimit, memoryLimit: sandboxMemoryLimit}
	sb.stdout = &wasmLogWriter{level: "info", host: host}
	sb.stderr = &wasmLogWriter{level: "warn", host: host}
	return sb
}

func (sb *wasmSandbox) Start() error {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.module != nil {
		return nil
	}
	return sb.startLocked()
}

// compileLocked builds the runtime, host imports and compiled module once.
func (sb *wasmSandbox) compileLocked() error {
	if sb.compiled != nil {
		return nil
	}
	ctx := context.Background()
	config := wazero.NewRuntimeConfig().
		WithCoreFeatures(wasmCoreFeatures).
		WithMemoryLimitPages(uint32(sb.memoryLimit / wasmPageSize)).
		WithCloseOnContextDone(true)
	// Share compiled code only within this install. Each runtime retains
	// its own module, host imports, linear memory and watchdog.
	if h := sb.host; h != nil {
		if h.parent != nil {
			h = h.parent
		}
		if h.wasmCache != nil {
			config = config.WithCompilationCache(h.wasmCache)
		}
	}
	runtime := wazero.NewRuntimeWithConfig(ctx, config)
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, runtime); err != nil {
		_ = runtime.Close(ctx)
		return fmt.Errorf("could not start the Wasm runtime: %w", err)
	}
	if err := sb.instantiateHostLocked(ctx, runtime); err != nil {
		_ = runtime.Close(ctx)
		return fmt.Errorf("could not start the Wasm runtime: %w", err)
	}
	compiled, err := runtime.CompileModule(ctx, sb.code)
	if err != nil {
		_ = runtime.Close(ctx)
		return &JSError{Message: "the server code is not a valid WebAssembly module: " + err.Error(), Code: "EvalError"}
	}
	exports := compiled.ExportedFunctions()
	if _, ok := exports[wasmCallExport]; !ok {
		_ = runtime.Close(ctx)
		return &JSError{Message: "the WebAssembly module does not export " + wasmCallExport + "; build it with a DynApp server SDK", Code: "EvalError"}
	}
	if _, hasStart := exports["_start"]; hasStart {
		if _, hasInit := exports["_initialize"]; !hasInit {
			_ = runtime.Close(ctx)
			return &JSError{Message: "the WebAssembly module is a WASI command; build it as a reactor (Go: -buildmode=c-shared, Rust: crate-type cdylib)", Code: "EvalError"}
		}
	}
	for _, def := range compiled.ImportedFunctions() {
		module, field, _ := def.Import()
		if module != wasmHostModule && module != wasi_snapshot_preview1.ModuleName {
			_ = runtime.Close(ctx)
			return &JSError{Message: fmt.Sprintf("the WebAssembly module imports %s.%s, which DynApp does not provide", module, field), Code: "EvalError"}
		}
	}
	sb.runtime, sb.compiled = runtime, compiled
	return nil
}

func (sb *wasmSandbox) instantiateHostLocked(ctx context.Context, runtime wazero.Runtime) error {
	builder := runtime.NewHostModuleBuilder(wasmHostModule)
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module) uint32 {
		return uint32(len(sb.input))
	}).Export("input_len")
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, ptr uint32) {
		if len(sb.input) > 0 && !m.Memory().Write(ptr, sb.input) {
			panic(errors.New("input_read: pointer out of range"))
		}
	}).Export("input_read")
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, ptr, length uint32) {
		data, ok := m.Memory().Read(ptr, length)
		if !ok {
			panic(errors.New("output_write: pointer out of range"))
		}
		sb.output, sb.outputSet = bytes.Clone(data), true
	}).Export("output_write")
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, opPtr, opLen, argsPtr, argsLen uint32) uint32 {
		if opLen > maxWasmOpLength || int64(argsLen) > min(sb.memoryLimit, maxWasmArgLength) {
			panic(errors.New("host_call: argument too large"))
		}
		op, ok := m.Memory().Read(opPtr, opLen)
		if !ok {
			panic(errors.New("host_call: pointer out of range"))
		}
		payload := []byte("null")
		if argsLen > 0 {
			args, ok := m.Memory().Read(argsPtr, argsLen)
			if !ok {
				panic(errors.New("host_call: pointer out of range"))
			}
			payload = args
		}
		opName, payloadText := string(op), string(payload)
		sb.watch.pause()
		reply := sb.host.dispatch(sb.callCtx, opName, payloadText)
		sb.watch.resume()
		sb.reply = []byte(reply)
		return uint32(len(sb.reply))
	}).Export("host_call")
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, ptr uint32) {
		if len(sb.reply) > 0 && !m.Memory().Write(ptr, sb.reply) {
			panic(errors.New("host_reply: pointer out of range"))
		}
	}).Export("host_reply")
	_, err := builder.Instantiate(ctx)
	return err
}

func (sb *wasmSandbox) startLocked() (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: %v", ErrSandboxCrashed, recovered)
		}
		if err != nil {
			sb.teardownLocked()
		}
	}()
	// Compiling is not charged to the call budget: a large Go module can
	// take a moment, and the result is reused across restarts.
	if err := sb.compileLocked(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	sb.cancel, sb.callCtx = cancel, ctx
	sb.watch = newWatchdog(cancel)
	sb.input, sb.reply, sb.output, sb.outputSet = nil, nil, nil, false
	config := wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions("_initialize").
		WithSysWalltime().WithSysNanotime().WithSysNanosleep().
		WithRandSource(rand.Reader).
		WithStdout(sb.stdout).WithStderr(sb.stderr).
		WithFSConfig(sb.host.wasiFSConfig(wazero.NewFSConfig()))
	sb.watch.start(sb.budget, sb.wallLimit)
	module, instErr := sb.runtime.InstantiateModule(ctx, sb.compiled, config)
	if timeout := sb.watch.stop("WebAssembly startup", nil); timeout != nil {
		if module != nil {
			_ = module.Close(context.Background())
		}
		return timeout
	}
	if instErr != nil {
		if module != nil {
			_ = module.Close(context.Background())
		}
		return &JSError{Message: "the server's WebAssembly module failed to start: " + instErr.Error(), Code: "EvalError"}
	}
	sb.module, sb.call = module, module.ExportedFunction(wasmCallExport)
	return nil
}

func (sb *wasmSandbox) Close() {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	sb.teardownLocked()
	if sb.runtime != nil {
		_ = sb.runtime.Close(context.Background())
	}
	sb.runtime, sb.compiled = nil, nil
}

// teardownLocked drops the instance; the compiled module stays for the next
// Start.
func (sb *wasmSandbox) teardownLocked() {
	if sb.cancel != nil {
		sb.cancel()
	}
	if sb.module != nil {
		func() {
			defer func() { _ = recover() }()
			_ = sb.module.Close(context.Background())
		}()
	}
	sb.module, sb.call, sb.cancel = nil, nil, nil
	sb.input, sb.reply, sb.output = nil, nil, nil
}

func (sb *wasmSandbox) Alive() bool {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.module != nil
}

func (sb *wasmSandbox) MemoryBytes() int64 {
	if !sb.mu.TryLock() {
		return 0
	}
	defer sb.mu.Unlock()
	if sb.module == nil || sb.module.Memory() == nil {
		return 0
	}
	return int64(sb.module.Memory().Size())
}

func (sb *wasmSandbox) Call(kind string, input any) (json.RawMessage, error) {
	payload, err := json.Marshal(map[string]any{"kind": kind, "input": input})
	if err != nil {
		return nil, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.module == nil {
		return nil, errSandboxStopped
	}
	sb.input, sb.reply, sb.output, sb.outputSet = payload, nil, nil, false
	sb.watch.start(sb.budget, sb.wallLimit)
	callErr := sb.invokeLocked()
	if timeout := sb.watch.stop(kind, input); timeout != nil {
		sb.teardownLocked()
		return nil, timeout
	}
	if callErr != nil {
		sb.teardownLocked()
		return nil, fmt.Errorf("%w: %v", ErrSandboxCrashed, callErr)
	}
	output, set := sb.output, sb.outputSet
	sb.input, sb.reply, sb.output = nil, nil, nil
	if !set {
		return nil, &JSError{Message: "the server's WebAssembly module returned no reply", Code: "NoReply"}
	}
	return decodeEnvelope(output)
}

func (sb *wasmSandbox) invokeLocked() (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%v", recovered)
		}
	}()
	_, err = sb.call.Call(sb.callCtx)
	return err
}

// wasmLogWriter turns the module's stdout/stderr into server log lines.
type wasmLogWriter struct {
	mu      sync.Mutex
	level   string
	host    *hostAPI
	pending []byte
}

func (w *wasmLogWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = append(w.pending, data...)
	for {
		index := bytes.IndexByte(w.pending, '\n')
		if index < 0 {
			break
		}
		w.emit(w.pending[:index])
		w.pending = w.pending[index+1:]
	}
	if len(w.pending) > maxWasmLogLine {
		w.emit(w.pending)
		w.pending = nil
	}
	return len(data), nil
}

func (w *wasmLogWriter) emit(line []byte) {
	line = bytes.TrimRight(line, "\r")
	if len(line) > maxWasmLogLine {
		line = line[:maxWasmLogLine]
	}
	if len(line) == 0 || w.host == nil || w.host.log == nil {
		return
	}
	w.host.log.Add(w.level, string(line))
}
