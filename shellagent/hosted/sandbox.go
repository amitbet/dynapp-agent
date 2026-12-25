package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// sandboxMemoryLimit is the default runtime memory (server.memoryMB
	// raises it up to maxSandboxMemoryMB).
	sandboxMemoryLimit = defaultSandboxMemoryMB << 20
	// defaultCallBudget is the execution time one call may use. Time
	// blocked inside host APIs (network, secret model) does not count;
	// defaultCallWallLimit caps the call as a whole.
	defaultCallBudget    = 10 * time.Second
	defaultCallWallLimit = 3 * time.Minute
)

// Server runtimes a package may declare in server.runtime.
const (
	RuntimeJS   = "js"
	RuntimeWasm = "wasm"
)

var (
	// ErrCallTimeout means a call exceeded its budget; the runtime was torn
	// down.
	ErrCallTimeout = errors.New("watchdog timeout")
	// ErrSandboxCrashed means the runtime failed (out of memory, Wasm trap);
	// it was torn down.
	ErrSandboxCrashed = errors.New("the server's runtime crashed")

	errSandboxStopped = errors.New("the server is not running")
)

// JSError is an error the server's code reported: a JavaScript exception, or
// an error a Wasm server returned. The name predates Wasm servers.
type JSError struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	Stack   string `json:"stack,omitempty"`
}

func (e *JSError) Error() string {
	if e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return e.Message
}

// sandbox runs one installed server's code. Every runtime speaks the same
// dispatch protocol: Call(kind, input) with kind one of check, handle, hook,
// assistant or tool, answered with the envelope decodeEnvelope reads. Host
// APIs reach the same hostAPI.dispatch whatever the runtime.
//
// Calls are serialized. After a timeout or crash the runtime is gone; Start
// builds a fresh one.
type sandbox interface {
	// Start builds the runtime and loads the server code.
	Start() error
	// Close tears the runtime down for good.
	Close()
	// Alive reports whether a runtime exists.
	Alive() bool
	// MemoryBytes is the size of the runtime's Wasm linear memory.
	MemoryBytes() int64
	// Call runs dispatch kind with input and returns the JSON result. It
	// returns *JSError when the server code reports an error,
	// ErrCallTimeout or ErrSandboxCrashed when the runtime had to be torn
	// down (the caller restarts it), and errSandboxStopped when there is no
	// runtime.
	Call(kind string, input any) (json.RawMessage, error)
}

// newSandbox builds the sandbox for spec's runtime. budget 0 keeps the
// default.
func newSandbox(spec *Spec, source []byte, host *hostAPI, budget time.Duration) (sandbox, error) {
	switch spec.Runtime {
	case RuntimeWasm:
		if spec.Service {
			sb := newServiceSandbox(source, host)
			if budget > 0 {
				sb.budget = budget
			}
			sb.memoryLimit = spec.MemoryBytes()
			return sb, nil
		}
		sb := newWasmSandbox(source, host)
		if budget > 0 {
			sb.budget = budget
		}
		sb.memoryLimit = spec.MemoryBytes()
		return sb, nil
	case RuntimeJS, "":
		if !utf8Valid(source) {
			return nil, errors.New("the server code is not UTF-8")
		}
		sb := newJSSandbox(spec.Entry, string(source), host)
		if budget > 0 {
			sb.budget = budget
		}
		sb.memoryLimit = spec.MemoryBytes()
		return sb, nil
	}
	return nil, fmt.Errorf("unknown server runtime %q", spec.Runtime)
}

// decodeEnvelope reads a dispatch reply: {"ok":true,"result":...} or
// {"ok":false,"error":{"message","code","stack"}}.
func decodeEnvelope(reply []byte) (json.RawMessage, error) {
	var envelope struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *JSError        `json:"error"`
	}
	if err := json.Unmarshal(reply, &envelope); err != nil {
		return nil, &JSError{Message: "the server returned a value that is not JSON"}
	}
	if !envelope.OK {
		if envelope.Error == nil {
			envelope.Error = &JSError{Message: "unknown error"}
		}
		return nil, envelope.Error
	}
	if len(envelope.Result) == 0 {
		envelope.Result = json.RawMessage("null")
	}
	return envelope.Result, nil
}

// watchdog cancels the runtime when a call has used its execution budget or its
// wall-clock limit. Time spent in host APIs is excluded from the budget.
// Timers carry the call's generation so a late timer never hits a later call.
type watchdog struct {
	mu             sync.Mutex
	cancel         context.CancelFunc
	generation     uint64
	remaining      time.Duration
	runningAt      time.Time
	budget         *time.Timer
	wall           *time.Timer
	startedAt      time.Time
	executionLimit time.Duration
	timeout        error
	active         bool
	// fresh (service runtimes) restores the whole budget at every yield
	// instead of carrying the remainder over.
	fresh bool
}

func newWatchdog(cancel context.CancelFunc) *watchdog { return &watchdog{cancel: cancel} }

func (w *watchdog) fire(generation uint64, limit string, duration time.Duration) {
	w.mu.Lock()
	hit := w.active && w.generation == generation && w.timeout == nil
	if hit {
		w.timeout = fmt.Errorf("%s limit of %s reached after %s elapsed", limit, duration, time.Since(w.startedAt).Round(time.Millisecond))
	}
	w.mu.Unlock()
	if hit {
		w.cancel()
	}
}

func (w *watchdog) timer(d time.Duration, limit string, duration time.Duration) *time.Timer {
	generation := w.generation
	return time.AfterFunc(d, func() { w.fire(generation, limit, duration) })
}

func (w *watchdog) start(budget, wall time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.generation++
	w.timeout, w.active, w.fresh = nil, true, false
	w.executionLimit = budget
	w.remaining = budget
	w.runningAt = time.Now()
	w.startedAt = w.runningAt
	w.budget = w.timer(budget, "execution", budget)
	w.wall = w.timer(wall, "wall-clock", wall)
}

func (w *watchdog) pause() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.active || w.budget == nil {
		return
	}
	if w.budget.Stop() {
		w.remaining -= time.Since(w.runningAt)
	}
	w.budget = nil
}

func (w *watchdog) resume() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.active || w.budget != nil || w.timeout != nil {
		return
	}
	if w.fresh {
		w.remaining = w.executionLimit
	}
	if w.remaining <= 0 {
		w.remaining = time.Millisecond
	}
	w.runningAt = time.Now()
	w.budget = w.timer(w.remaining, "execution", w.executionLimit)
}

// startService arms the watchdog for a long-running service runtime: no
// wall clock, and every yield (pause/resume or yield) restores the full
// budget, so only guest execution between yields is capped.
func (w *watchdog) startService(budget time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.generation++
	w.timeout, w.active, w.fresh = nil, true, true
	w.executionLimit, w.remaining = budget, budget
	w.runningAt = time.Now()
	w.startedAt = w.runningAt
	w.budget = w.timer(budget, "execution", budget)
	w.wall = nil
}

// yield restarts the execution budget without stopping the clock: the
// guest made a quick host call. A timer that already fired stays fired.
func (w *watchdog) yield() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.active || !w.fresh || w.budget == nil || w.timeout != nil {
		return
	}
	if w.budget.Stop() {
		w.runningAt = time.Now()
		w.budget.Reset(w.executionLimit)
	}
}

// fired returns why the watchdog cancelled the runtime, or nil.
func (w *watchdog) fired() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.timeout
}

// stop ends the call and reports whether the watchdog fired.
func (w *watchdog) stop(kind string, input any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.budget != nil {
		w.budget.Stop()
		w.budget = nil
	}
	if w.wall != nil {
		w.wall.Stop()
		w.wall = nil
	}
	w.active = false
	if w.timeout == nil {
		return nil
	}
	if kind == "handle" {
		kind = "HTTP request"
	} else if kind == "hook" {
		args, _ := input.(map[string]any)
		if name, _ := args["name"].(string); name != "" {
			kind = name
		}
	}
	return fmt.Errorf("%w during %s: %v; runtime stopped", ErrCallTimeout, kind, w.timeout)
}

func utf8Valid(data []byte) bool { return utf8.Valid(data) }
