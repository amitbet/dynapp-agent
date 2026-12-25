package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// Service mode (server.service, capability wasm.service).
//
// A serviceSandbox keeps one Wasm instance running for the life of the
// server. Start instantiates the module (running _initialize), calls the
// exported dynapp_serve() on its own goroutine and waits for the guest to
// report service.ready. dynapp_serve never returns while the runtime is
// healthy.
//
// Every agent call becomes an event {id, kind, input}. The guest takes
// events by keeping a service.next long-poll op outstanding and answers
// each with service.reply {id, reply}; the guest handles events
// concurrently. Host APIs are asynchronous (host_start / host_done /
// host_result, service_ops.go); completions ring the doorbell device
// (service_wasi.go), which wakes the guest's idle poll.
//
// Failure model:
//   - dynapp_serve returning or trapping, or the watchdog firing (guest
//     execution between yields over the call budget), ends the instance:
//     every waiting event fails with a runtimeLostError, Alive() reports
//     false and onCrash (set by the server) runs the restart and
//     crash-loop logic.
//   - An event without a reply within eventDeadline (3 min) fails alone
//     (errEventDeadline); the instance keeps running.
//   - At most maxServiceEvents events are in flight. Further calls wait
//     for a slot (bounded by the same deadline) rather than failing, so a
//     short burst queues instead of producing errors.
const (
	wasmServeExport = "dynapp_serve"

	maxServiceEvents = 64
	// serviceReadyTimeout bounds Start's wait for service.ready.
	serviceReadyTimeout = 10 * time.Second
	// serviceStopWait bounds how long Close waits for the guest and for
	// host ops that ignore cancellation.
	serviceStopWait = 10 * time.Second
)

var (
	// errEventDeadline: an event got no reply in time. Only that call
	// failed; the runtime keeps running.
	errEventDeadline = errors.New("the server did not answer in time")
	// errRuntimeLost marks calls that were waiting when a service
	// runtime ended. The restart is handled once, through onCrash, not by
	// each caller.
	errRuntimeLost = errors.New("the server's runtime stopped")
)

// runtimeLostError is returned to every call waiting on a service
// runtime that ended. It deliberately does not unwrap to ErrCallTimeout
// or ErrSandboxCrashed: server.call restarts the runtime for those, and a
// crash with many calls in flight must restart it (and count towards the
// crash loop) once.
type runtimeLostError struct {
	cause   error
	timeout bool
}

func (e *runtimeLostError) Error() string {
	return errRuntimeLost.Error() + ": " + e.cause.Error()
}

func (e *runtimeLostError) Is(target error) bool { return target == errRuntimeLost }

// serviceTimedOut reports whether err means a service event ran out of
// time (its deadline, or the watchdog ended the runtime): HTTP 504.
func serviceTimedOut(err error) bool {
	if errors.Is(err, errEventDeadline) {
		return true
	}
	var lost *runtimeLostError
	return errors.As(err, &lost) && lost.timeout
}

type serviceSandbox struct {
	mu          sync.Mutex
	code        []byte
	host        *hostAPI
	budget      time.Duration
	memoryLimit int64
	// eventDeadline is the reply deadline per event (tests shorten it).
	eventDeadline time.Duration
	// onCrash runs (on its own goroutine) when a started instance ends by
	// itself: the server restarts it. Set before Start.
	onCrash func(error)

	runtime  wazero.Runtime
	compiled wazero.CompiledModule

	// inst is the running instance (nil before Start and after Close);
	// live mirrors it for lock-free reads.
	inst *serviceInstance
	live atomic.Pointer[serviceInstance]

	stdout, stderr *wasmLogWriter
}

func newServiceSandbox(code []byte, host *hostAPI) *serviceSandbox {
	sb := &serviceSandbox{code: code, host: host, budget: defaultCallBudget, memoryLimit: sandboxMemoryLimit, eventDeadline: defaultCallWallLimit}
	sb.stdout = &wasmLogWriter{level: "info", host: host}
	sb.stderr = &wasmLogWriter{level: "warn", host: host}
	return sb
}

// serviceEvent is one agent call waiting for the guest.
type serviceEvent struct {
	id      uint64
	message []byte // the service.next reply carrying the event
	reply   chan []byte
}

type serviceInstanceKey struct{}

func serviceInstanceFrom(ctx context.Context) *serviceInstance {
	inst, _ := ctx.Value(serviceInstanceKey{}).(*serviceInstance)
	return inst
}

// serviceInstance is one running module.
type serviceInstance struct {
	sb     *serviceSandbox
	ctx    context.Context
	cancel context.CancelFunc
	watch  *watchdog
	module api.Module

	started atomic.Bool // service.ready seen and Start returned
	closing atomic.Bool // Close (or a failed Start) is tearing it down

	ready     chan struct{}
	readyOnce sync.Once
	dead      chan struct{}
	deathOnce sync.Once
	cause     error // why the instance ended; set before dead closes
	serveDone chan struct{}

	memoryBytes atomic.Int64
	// polls counts poll_oneoff calls and sleeps the ones that blocked
	// (idle-CPU instrumentation).
	polls, sleeps atomic.Int64

	// Event state, under mu.
	mu       sync.Mutex
	eventSeq uint64
	queue    []*serviceEvent
	nexts    []uint32
	pending  map[uint64]*serviceEvent
	slots    chan struct{}

	ops serviceOps
	// callSpin and frameSpin size the SQL function busy-waits
	// (db_functions.go); frameMissAt is when frameReply last stopped
	// waiting for a frame (UnixNano, 0 when none).
	callSpin, frameSpin adaptiveSpin
	frameMissAt         atomic.Int64
	// syncReply is the last host_call reply; touched only by the guest's
	// thread.
	syncReply []byte
}

func (sb *serviceSandbox) newInstance() *serviceInstance {
	ctx, cancel := context.WithCancel(context.Background())
	inst := &serviceInstance{sb: sb, cancel: cancel, ready: make(chan struct{}), dead: make(chan struct{}), serveDone: make(chan struct{}),
		pending: map[uint64]*serviceEvent{}, slots: make(chan struct{}, maxServiceEvents)}
	inst.ctx = context.WithValue(ctx, serviceInstanceKey{}, inst)
	inst.watch = newWatchdog(cancel)
	inst.ops.init(inst)
	return inst
}

func (sb *serviceSandbox) Start() error {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.inst != nil {
		if !sb.inst.isDead() {
			return nil
		}
		sb.inst.shutdown()
		sb.inst = nil
	}
	if err := sb.compileLocked(); err != nil {
		return err
	}
	inst := sb.newInstance()
	if err := inst.boot(); err != nil {
		inst.shutdown()
		return err
	}
	inst.started.Store(true)
	sb.inst = inst
	sb.live.Store(inst)
	return nil
}

func (sb *serviceSandbox) compileLocked() error {
	if sb.compiled != nil {
		return nil
	}
	ctx := context.Background()
	runtime := newWasmRuntime(sb.host, sb.memoryLimit)
	if err := instantiateWASI(ctx, runtime, servicePoll); err != nil {
		_ = runtime.Close(ctx)
		return fmt.Errorf("could not start the Wasm runtime: %w", err)
	}
	if err := sb.instantiateHost(ctx, runtime); err != nil {
		_ = runtime.Close(ctx)
		return fmt.Errorf("could not start the Wasm runtime: %w", err)
	}
	compiled, err := compileWasm(ctx, runtime, sb.code, wasmServeExport,
		"server.service needs a service-mode build (Go: import _ \"github.com/amitbet/dynapp-agent/wasmserver/service\")")
	if err != nil {
		_ = runtime.Close(ctx)
		return err
	}
	sb.runtime, sb.compiled = runtime, compiled
	return nil
}

// boot instantiates the module, starts dynapp_serve and waits for
// service.ready.
func (inst *serviceInstance) boot() (err error) {
	sb := inst.sb
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: %v", ErrSandboxCrashed, recovered)
		}
	}()
	config := wasmModuleConfig(sb.host, sb.stdout, sb.stderr, wasmMount{fs: serviceFS{inst: inst}, guestPath: serviceDeviceMount})
	inst.watch.startService(sb.budget)
	module, instErr := sb.runtime.InstantiateModule(inst.ctx, sb.compiled, config)
	if fired := inst.watch.fired(); fired != nil {
		if module != nil {
			_ = module.Close(context.Background())
		}
		return fmt.Errorf("%w during WebAssembly startup: %v; runtime stopped", ErrCallTimeout, fired)
	}
	if instErr != nil {
		if module != nil {
			_ = module.Close(context.Background())
		}
		return &JSError{Message: "the server's WebAssembly module failed to start: " + instErr.Error(), Code: "EvalError"}
	}
	inst.module = module
	inst.noteMemory(module)
	serve := module.ExportedFunction(wasmServeExport)
	go inst.serve(serve)
	timer := time.NewTimer(serviceReadyTimeout)
	defer timer.Stop()
	select {
	case <-inst.ready:
		return nil
	case <-inst.dead:
		return inst.cause
	case <-timer.C:
		return fmt.Errorf("%w: the service did not report service.ready within %v", ErrCallTimeout, serviceReadyTimeout)
	}
}

// serve runs dynapp_serve until it returns, traps or is cancelled.
func (inst *serviceInstance) serve(fn api.Function) {
	defer close(inst.serveDone)
	var callErr error
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				callErr = fmt.Errorf("%v", recovered)
			}
		}()
		_, callErr = fn.Call(inst.ctx)
	}()
	var cause error
	switch fired := inst.watch.fired(); {
	case fired != nil:
		cause = fmt.Errorf("%w: the guest ran for %v without yielding (%v); runtime stopped", ErrCallTimeout, inst.sb.budget, fired)
	case inst.closing.Load():
		cause = errSandboxStopped
	case callErr != nil:
		cause = fmt.Errorf("%w: %v", ErrSandboxCrashed, callErr)
	default:
		cause = fmt.Errorf("%w: %s returned", ErrSandboxCrashed, wasmServeExport)
	}
	inst.die(cause)
	if inst.started.Load() && !inst.closing.Load() {
		if onCrash := inst.sb.onCrash; onCrash != nil {
			go onCrash(cause)
		}
	}
}

// die ends the instance once: waiting events fail and host ops are
// cancelled.
func (inst *serviceInstance) die(cause error) {
	inst.deathOnce.Do(func() {
		inst.cause = cause
		close(inst.dead)
		inst.cancel()
	})
}

func (inst *serviceInstance) isDead() bool {
	select {
	case <-inst.dead:
		return true
	default:
		return false
	}
}

// shutdown tears the instance down and waits (bounded) for the guest and
// host ops to stop, so nothing outlives it.
func (inst *serviceInstance) shutdown() {
	inst.closing.Store(true)
	inst.die(errSandboxStopped)
	timer := time.NewTimer(serviceStopWait)
	defer timer.Stop()
	if inst.module != nil {
		select {
		case <-inst.serveDone:
		case <-timer.C:
			if log := inst.sb.host; log != nil && log.log != nil {
				log.log.Add("warn", "the service runtime did not stop in time")
			}
		}
		func() {
			defer func() { _ = recover() }()
			_ = inst.module.Close(context.Background())
		}()
	}
	inst.watch.stop("service", nil)
	inst.ops.wait(timer.C)
}

func (sb *serviceSandbox) Close() {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.inst != nil {
		sb.inst.shutdown()
		sb.inst = nil
	}
	sb.live.Store(nil)
	if sb.runtime != nil {
		_ = sb.runtime.Close(context.Background())
	}
	sb.runtime, sb.compiled = nil, nil
}

func (sb *serviceSandbox) Alive() bool {
	inst := sb.live.Load()
	return inst != nil && !inst.isDead()
}

func (sb *serviceSandbox) MemoryBytes() int64 {
	if inst := sb.live.Load(); inst != nil && !inst.isDead() {
		return inst.memoryBytes.Load()
	}
	return 0
}

// noteMemory records the linear memory size. Called from host functions,
// on the guest's thread, so reading it never races with memory.grow.
func (inst *serviceInstance) noteMemory(mod api.Module) {
	if mem := mod.Memory(); mem != nil {
		inst.memoryBytes.Store(int64(mem.Size()))
	}
}

// Call delivers one event and waits for the guest's reply.
func (sb *serviceSandbox) Call(kind string, input any) (json.RawMessage, error) {
	inst := sb.live.Load()
	if inst == nil || inst.isDead() {
		return nil, errSandboxStopped
	}
	deadline := time.NewTimer(sb.eventDeadline)
	defer deadline.Stop()
	select {
	case inst.slots <- struct{}{}:
	case <-inst.dead:
		return nil, inst.lostError()
	case <-deadline.C:
		return nil, fmt.Errorf("%w: %s waited %v for a free event slot (%d in flight)", errEventDeadline, describeCall(kind, input), sb.eventDeadline, maxServiceEvents)
	}
	defer func() { <-inst.slots }()

	inst.mu.Lock()
	inst.eventSeq++
	id := inst.eventSeq
	inst.mu.Unlock()
	event, err := json.Marshal(struct {
		ID    uint64 `json:"id"`
		Kind  string `json:"kind"`
		Input any    `json:"input"`
	}{id, kind, input})
	if err != nil {
		return nil, err
	}
	ev := &serviceEvent{id: id, message: append(append([]byte(`{"result":`), event...), '}'), reply: make(chan []byte, 1)}
	if !inst.enqueue(ev) {
		return nil, inst.lostError()
	}
	select {
	case reply := <-ev.reply:
		return decodeEnvelope(reply)
	case <-inst.dead:
		select {
		case reply := <-ev.reply:
			return decodeEnvelope(reply)
		default:
		}
		return nil, inst.lostError()
	case <-deadline.C:
		inst.abandon(ev)
		return nil, fmt.Errorf("%w: %s got no reply within %v", errEventDeadline, describeCall(kind, input), sb.eventDeadline)
	}
}

func (inst *serviceInstance) lostError() error {
	<-inst.dead
	if inst.cause == errSandboxStopped {
		return errSandboxStopped
	}
	return &runtimeLostError{cause: inst.cause, timeout: errors.Is(inst.cause, ErrCallTimeout)}
}

// enqueue hands ev to a waiting service.next or queues it.
func (inst *serviceInstance) enqueue(ev *serviceEvent) bool {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.isDead() {
		return false
	}
	inst.pending[ev.id] = ev
	if len(inst.nexts) > 0 {
		next := inst.nexts[0]
		inst.nexts = inst.nexts[1:]
		inst.ops.complete(next, ev.message)
		return true
	}
	inst.queue = append(inst.queue, ev)
	return true
}

// abandon forgets an event whose caller gave up; a late reply is ignored.
func (inst *serviceInstance) abandon(ev *serviceEvent) {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	delete(inst.pending, ev.id)
	for i, queued := range inst.queue {
		if queued == ev {
			inst.queue = append(inst.queue[:i], inst.queue[i+1:]...)
			break
		}
	}
}

// ---- service.* ops (handled here, not by hostAPI.run) ----

const maxServiceNexts = 64

// serviceOp runs a service.* op started with host_start. It completes id
// now, or (service.next with no event queued) later.
func (inst *serviceInstance) serviceOp(id uint32, op string, args []byte) {
	switch op {
	case "service.ready":
		inst.readyOnce.Do(func() { close(inst.ready) })
		inst.ops.complete(id, []byte(`{"result":null}`))
	case "service.reply":
		inst.ops.complete(id, []byte(inst.reply(args)))
	case "service.frame":
		inst.ops.complete(id, []byte(inst.frameReply(args, false)))
	case "service.next":
		inst.mu.Lock()
		defer inst.mu.Unlock()
		if len(inst.queue) > 0 {
			ev := inst.queue[0]
			inst.queue = inst.queue[1:]
			inst.ops.complete(id, ev.message)
			return
		}
		if len(inst.nexts) >= maxServiceNexts {
			inst.ops.complete(id, []byte(busyReply("too many service.next calls outstanding")))
			return
		}
		inst.nexts = append(inst.nexts, id)
	default:
		inst.ops.complete(id, []byte(encodeReply(nil, invalid("unknown host function %q", op))))
	}
}

// syncServiceOp runs a service.* op called with the synchronous host_call.
func (inst *serviceInstance) syncServiceOp(op string, args []byte) string {
	switch op {
	case "service.ready":
		inst.readyOnce.Do(func() { close(inst.ready) })
		return `{"result":null}`
	case "service.reply":
		return inst.reply(args)
	case "service.frame":
		return inst.frameReply(args, true)
	case "service.next":
		return encodeReply(nil, invalid("service.next is a long-poll; start it with host_start"))
	}
	return encodeReply(nil, invalid("unknown host function %q", op))
}

// reply answers an event: args {id, reply}, reply being the dispatch
// envelope.
func (inst *serviceInstance) reply(args []byte) string {
	var message struct {
		ID    uint64          `json:"id"`
		Reply json.RawMessage `json:"reply"`
	}
	if err := json.Unmarshal(args, &message); err != nil || message.ID == 0 || len(message.Reply) == 0 {
		return encodeReply(nil, invalid("service.reply takes {id, reply}"))
	}
	inst.mu.Lock()
	ev := inst.pending[message.ID]
	delete(inst.pending, message.ID)
	inst.mu.Unlock()
	if ev == nil {
		// Unknown, already answered, or abandoned after its deadline.
		return encodeReply(nil, &hostError{Code: "NotFound", Message: "no event is waiting for this reply"})
	}
	ev.reply <- []byte(message.Reply)
	return `{"result":null}`
}

func busyReply(message string) string {
	return encodeReply(nil, &hostError{Code: "Busy", Message: message})
}
