package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// Asynchronous host ops for service runtimes.
//
// ABI (module "dynapp", all i32), besides the v1 imports:
//
//	host_start(op, opLen, args, argsLen) -> id   start op; id > 0
//	host_done(ptr, max) -> n                      write up to max completed
//	                                              (id u32, len u32) pairs
//	host_result(id, ptr)                          copy id's reply to ptr,
//	                                              then forget it
//
// host_start returns at once. The op runs on a host goroutine; its reply
// ({"result":…} or {"error":…}, exactly what host_call returns) is kept
// until host_result copies it. While any completion has not been taken
// with host_done the /dynapp/events doorbell is readable. host_call and
// host_reply keep working synchronously (they block the whole instance,
// so they suit startup code that runs before dynapp_serve).
//
// Limits per instance: serviceWorkers ops execute at once; up to
// maxServiceOps may be outstanding: started and not yet collected with
// host_result (running, waiting for a worker, or completed with the reply
// held for the guest). One more completes immediately with code Busy, as
// does any op started while the uncollected replies hold more than
// maxRetainedResultBytes, so a guest that starts ops faster than it
// collects them cannot grow host memory outside its own memory limit.
// Long-poll ops (serviceLongPollOps) and service.next do not use workers
// or count against maxServiceOps: they wait for something to deliver, so
// they have their own small allowance (maxServiceLongPolls,
// maxServiceNexts), also held until collected. A guest that leaves more
// than maxUncollectedOps ids (of any kind, Busy replies included)
// uncollected traps. Everything held is freed with the instance.
//
// Concurrency classification. Classic Wasm servers already reach
// hostAPI.run from several goroutines: read workers and isolated jobs
// route every op except db.* to the parent hostAPI (hostAPI.run), and
// downloads run beside calls. The audit of the state each op touches:
//
//	serial (one mutex per instance):
//	  db.* without "conn" or "cursor" (db.exec, db.query on the default
//	  connection): one *sql.Conn shared by every handler, holding the
//	  guest's transaction state and open row cursors; statements must not
//	  overlap on it. Calls that carry conn/cursor use their own handle,
//	  which locks itself, and run concurrently.
//	concurrent, guarded by their own locks:
//	  blobs.put/get/delete/usage/read/zip, image.* on blobs (blobMu; the
//	  zip central-directory cache is documented as protected by blobMu);
//	  net.download/net.downloadStatus (work.mu); ws.send/sendMany/close/
//	  list (wsHub.mu, per-connection atomics and channels);
//	  media.stopTranscode (mediaJobs.mu); media.indexKeyframes
//	  (indexStore.mu, non-blocking queue); media.remuxPlan (remuxCache.mu;
//	  a slow plan serializes other plans only); log (serverLog.mu).
//	concurrent, no shared mutable state:
//	  config.get (reads the package under server.mu and config.json),
//	  fs.* (os.Root per call), media.probe/extractImage/extractSubtitle
//	  (subprocesses), image.info/resize, net.request (per-call client
//	  copy), secrets.* (the scanner is shared with the assistant already),
//	  crypto.*, uuid, randomBase64.
//	long-poll (own allowance, no worker): fs.watch, service.next.
//	no worker (see serviceUnpooledOp): db.*; a serial db op takes the
//	serial mutex, and never a worker slot, so it never holds a slot
//	while it waits for the mutex.
//
// Ops this file does not know default to concurrent: a new op that needs
// serialization must take its own lock (or be added to serviceSerialOp).
const (
	serviceWorkers      = 32
	maxServiceOps       = 256
	maxServiceLongPolls = 8
	// maxRetainedResultBytes bounds the completed replies waiting for
	// host_result (checked when an op starts; ops already running may
	// add their replies beyond it).
	maxRetainedResultBytes = 64 << 20
	// maxUncollectedOps bounds the ids started and not collected, of
	// every kind.
	maxUncollectedOps = 4096
)

// serviceLongPollOps complete when there is something to deliver.
var serviceLongPollOps = map[string]bool{"fs.watch": true}

// serviceUnpooledOp reports whether op runs without a worker slot. db.*
// ops wait on locks (their connection handle's, and the serial mutex
// without a conn) and, during a statement that calls guest SQL
// functions, on the guest itself. Holding a worker slot meanwhile would
// let queued statements take every slot and starve the ops the guest
// needs to make progress (its other handlers, or the function callbacks
// the statement waits for) until deadlines fire. They are bounded
// without the pool: one statement runs per handle (at most maxDBHandles
// plus the default connection), db.open is limited by maxDBHandles, and
// waiting ops count against maxServiceOps.
func serviceUnpooledOp(op string) bool { return strings.HasPrefix(op, "db.") }

// serviceSerialOp reports whether op must run under the instance's serial
// mutex (see the classification above).
func serviceSerialOp(op string, args []byte) bool {
	if !strings.HasPrefix(op, "db.") {
		return false
	}
	var handle struct {
		Conn   json.RawMessage `json:"conn"`
		Cursor json.RawMessage `json:"cursor"`
	}
	_ = json.Unmarshal(args, &handle)
	return isJSONNull(handle.Conn) && isJSONNull(handle.Cursor)
}

func isJSONNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || string(raw) == "null"
}

// serviceOps tracks one instance's async ops.
type serviceOps struct {
	inst *serviceInstance

	mu      sync.Mutex
	nextID  uint32
	results map[uint32][]byte
	done    []uint32
	// held lists the started ids not yet collected, with the allowance
	// each counts against (outstanding or longPolls).
	held        map[uint32]opAllowance
	outstanding int
	longPolls   int
	retained    int64 // bytes in results

	bell    chan struct{} // capacity 1; rung on each completion
	workers chan struct{} // semaphore of serviceWorkers
	serial  sync.Mutex
	wg      sync.WaitGroup
}

// opAllowance is what an id counts against until it is collected.
type opAllowance uint8

const (
	allowanceNone opAllowance = iota // service.* and refused ops
	allowanceOps
	allowanceLongPoll
)

func (o *serviceOps) init(inst *serviceInstance) {
	o.inst = inst
	o.results = map[uint32][]byte{}
	o.held = map[uint32]opAllowance{}
	o.bell = make(chan struct{}, 1)
	o.workers = make(chan struct{}, serviceWorkers)
}

func (inst *serviceInstance) hasCompletions() bool {
	inst.ops.mu.Lock()
	defer inst.ops.mu.Unlock()
	return len(inst.ops.done) > 0
}

func (o *serviceOps) newIDLocked() uint32 {
	for {
		o.nextID++
		if o.nextID == 0 {
			continue
		}
		if _, used := o.held[o.nextID]; !used {
			return o.nextID
		}
	}
}

// complete stores id's reply and rings the doorbell.
func (o *serviceOps) complete(id uint32, reply []byte) {
	o.mu.Lock()
	if _, held := o.held[id]; !held {
		// The guest is gone or never had this id (a late service.next
		// completion after a restart); nothing will collect it.
		o.mu.Unlock()
		return
	}
	o.results[id] = reply
	o.retained += int64(len(reply))
	o.done = append(o.done, id)
	o.mu.Unlock()
	select {
	case o.bell <- struct{}{}:
	default:
	}
}

// start begins op as id. It never blocks the guest.
func (o *serviceOps) start(op string, args []byte) uint32 {
	o.mu.Lock()
	if len(o.held) >= maxUncollectedOps {
		o.mu.Unlock()
		panic(fmt.Errorf("host_start: %d host operations were started and never collected with host_result", maxUncollectedOps))
	}
	id := o.newIDLocked()
	o.held[id] = allowanceNone
	o.mu.Unlock()
	inst := o.inst
	if strings.HasPrefix(op, "service.") {
		inst.serviceOp(id, op, args)
		return id
	}
	if inst.ctx.Err() != nil {
		o.complete(id, []byte(encodeReply(nil, errSandboxStopped)))
		return id
	}
	long := serviceLongPollOps[op]
	o.mu.Lock()
	switch {
	case long && o.longPolls >= maxServiceLongPolls:
		o.mu.Unlock()
		o.complete(id, []byte(busyReply("too many long-poll host operations outstanding")))
		return id
	case !long && o.outstanding >= maxServiceOps:
		o.mu.Unlock()
		o.complete(id, []byte(busyReply(fmt.Sprintf("too many host operations outstanding (%d started and not collected)", maxServiceOps))))
		return id
	case o.retained > maxRetainedResultBytes:
		o.mu.Unlock()
		o.complete(id, []byte(busyReply(fmt.Sprintf("completed host operation results waiting to be collected hold more than %d MiB", maxRetainedResultBytes>>20))))
		return id
	case long:
		o.longPolls++
		o.held[id] = allowanceLongPoll
	default:
		o.outstanding++
		o.held[id] = allowanceOps
	}
	o.wg.Add(1)
	o.mu.Unlock()
	go func() {
		defer o.wg.Done()
		o.complete(id, []byte(o.execute(op, args, long)))
	}()
	return id
}

func (o *serviceOps) execute(op string, args []byte, long bool) string {
	if !long && !serviceUnpooledOp(op) {
		select {
		case o.workers <- struct{}{}:
			defer func() { <-o.workers }()
		case <-o.inst.ctx.Done():
			return encodeReply(nil, errSandboxStopped)
		}
	}
	return o.run(op, args)
}

// run executes a hostAPI op, serialized when the classification says so.
func (o *serviceOps) run(op string, args []byte) string {
	if serviceSerialOp(op, args) {
		o.serial.Lock()
		defer o.serial.Unlock()
	}
	payload := "null"
	if len(args) > 0 {
		payload = string(args)
	}
	return o.inst.sb.host.dispatch(o.inst.ctx, op, payload)
}

// take moves up to max completions out of the done list.
func (o *serviceOps) take(max int) (ids []uint32, sizes []uint32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := min(max, len(o.done))
	for _, id := range o.done[:n] {
		ids = append(ids, id)
		sizes = append(sizes, uint32(len(o.results[id])))
	}
	o.done = o.done[n:]
	if len(o.done) == 0 {
		o.done = nil
	}
	return ids, sizes
}

// result removes and returns id's reply, releasing its allowance.
func (o *serviceOps) result(id uint32) ([]byte, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	reply, ok := o.results[id]
	if !ok {
		return nil, false
	}
	delete(o.results, id)
	o.retained -= int64(len(reply))
	switch o.held[id] {
	case allowanceOps:
		o.outstanding--
	case allowanceLongPoll:
		o.longPolls--
	}
	delete(o.held, id)
	return reply, true
}

// wait waits for running ops until timeout fires.
func (o *serviceOps) wait(timeout <-chan time.Time) {
	finished := make(chan struct{})
	go func() {
		o.wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-timeout:
	}
}

// ---- host module ----

// readGuest copies length bytes at ptr (the guest may reuse its buffer).
func readGuest(m api.Module, ptr, length uint32, what string) []byte {
	data, ok := m.Memory().Read(ptr, length)
	if !ok {
		panic(errors.New(what + ": pointer out of range"))
	}
	return bytes.Clone(data)
}

func (sb *serviceSandbox) readOp(m api.Module, opPtr, opLen, argsPtr, argsLen uint32, what string) (string, []byte) {
	if opLen > maxWasmOpLength || int64(argsLen) > min(sb.memoryLimit, maxWasmArgLength) {
		panic(errors.New(what + ": argument too large"))
	}
	op := string(readGuest(m, opPtr, opLen, what))
	var args []byte
	if argsLen > 0 {
		args = readGuest(m, argsPtr, argsLen, what)
	}
	return op, args
}

func mustInstance(ctx context.Context, what string) *serviceInstance {
	inst := serviceInstanceFrom(ctx)
	if inst == nil {
		panic(errors.New(what + ": no service runtime"))
	}
	return inst
}

func (sb *serviceSandbox) instantiateHost(ctx context.Context, runtime wazero.Runtime) error {
	builder := runtime.NewHostModuleBuilder(wasmHostModule)
	// The v1 per-call imports exist so SDK modules link; dynapp_call is
	// never called in service mode.
	unavailable := func(name string) func(context.Context, api.Module) {
		return func(context.Context, api.Module) {
			panic(errors.New(name + " is not available in service mode"))
		}
	}
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module) uint32 {
		unavailable("input_len")(ctx, m)
		return 0
	}).Export("input_len")
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, _ uint32) {
		unavailable("input_read")(ctx, m)
	}).Export("input_read")
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, _, _ uint32) {
		unavailable("output_write")(ctx, m)
	}).Export("output_write")

	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, opPtr, opLen, argsPtr, argsLen uint32) uint32 {
		inst := mustInstance(ctx, "host_call")
		op, args := sb.readOp(m, opPtr, opLen, argsPtr, argsLen, "host_call")
		inst.noteMemory(m)
		inst.watch.pause()
		var reply string
		if strings.HasPrefix(op, "service.") {
			reply = inst.syncServiceOp(op, args)
		} else {
			reply = inst.ops.run(op, args)
		}
		inst.watch.resume()
		inst.syncReply = []byte(reply)
		return uint32(len(inst.syncReply))
	}).Export("host_call")
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, ptr uint32) {
		inst := mustInstance(ctx, "host_reply")
		if len(inst.syncReply) > 0 && !m.Memory().Write(ptr, inst.syncReply) {
			panic(errors.New("host_reply: pointer out of range"))
		}
		inst.syncReply = nil
	}).Export("host_reply")

	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, opPtr, opLen, argsPtr, argsLen uint32) uint32 {
		inst := mustInstance(ctx, "host_start")
		op, args := sb.readOp(m, opPtr, opLen, argsPtr, argsLen, "host_start")
		inst.noteMemory(m)
		inst.watch.yield()
		return inst.ops.start(op, args)
	}).Export("host_start")
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, ptr, max uint32) uint32 {
		inst := mustInstance(ctx, "host_done")
		inst.watch.yield()
		if max == 0 {
			return 0
		}
		if _, ok := m.Memory().Read(ptr, max*8); !ok {
			panic(errors.New("host_done: pointer out of range"))
		}
		ids, sizes := inst.ops.take(int(min(max, 1024)))
		for i, id := range ids {
			m.Memory().WriteUint32Le(ptr+uint32(i)*8, id)
			m.Memory().WriteUint32Le(ptr+uint32(i)*8+4, sizes[i])
		}
		return uint32(len(ids))
	}).Export("host_done")
	builder.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, id, ptr uint32) {
		inst := mustInstance(ctx, "host_result")
		reply, ok := inst.ops.result(id)
		if !ok {
			panic(errors.New("host_result: no completed operation with this id"))
		}
		if len(reply) > 0 && !m.Memory().Write(ptr, reply) {
			panic(errors.New("host_result: pointer out of range"))
		}
	}).Export("host_result")
	exportNativeOps(builder)
	_, err := builder.Instantiate(ctx)
	return err
}

// exportServiceStubs adds the service-mode imports to the per-call
// runtime, so a module built with service support also runs without
// server.service. They trap if called.
func exportServiceStubs(builder wazero.HostModuleBuilder) {
	stub := func(name string) error {
		return errors.New(name + " is only available in service mode (server.service)")
	}
	builder.NewFunctionBuilder().WithFunc(func(context.Context, api.Module, uint32, uint32, uint32, uint32) uint32 {
		panic(stub("host_start"))
	}).Export("host_start")
	builder.NewFunctionBuilder().WithFunc(func(context.Context, api.Module, uint32, uint32) uint32 {
		panic(stub("host_done"))
	}).Export("host_done")
	builder.NewFunctionBuilder().WithFunc(func(context.Context, api.Module, uint32, uint32) {
		panic(stub("host_result"))
	}).Export("host_result")
}
