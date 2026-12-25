//go:build wasip1

package service

import (
	"os"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"github.com/amitbet/dynapp-agent/wasmserver/internal/rt"
)

// Service-mode ABI; see shellagent/hosted/service_ops.go in the agent.

//go:wasmimport dynapp host_start
func hostStart(op unsafe.Pointer, opLen uint32, args unsafe.Pointer, argsLen uint32) uint32

//go:wasmimport dynapp host_done
func hostDone(ptr unsafe.Pointer, max uint32) uint32

//go:wasmimport dynapp host_result
func hostResult(id uint32, ptr unsafe.Pointer)

//go:wasmimport dynapp host_call
func hostCall(op unsafe.Pointer, opLen uint32, args unsafe.Pointer, argsLen uint32) uint32

//go:wasmimport dynapp host_reply
func hostReply(ptr unsafe.Pointer)

const doorbellPath = "/dynapp/events"

var (
	mu      sync.Mutex
	waiters = map[uint32]chan []byte{}
)

// call starts op on the host and parks the calling goroutine until the
// pump delivers its reply. Inside a SQL function (served on the event
// loop, see serveFrame) it fails at once instead: the statement that
// called the function holds its connection, and an operation that needs
// it would wait until the callback's deadline.
func call(op string, args []byte) []byte {
	if inFrame {
		return errInFrame
	}
	opBytes := []byte(op)
	reply := make(chan []byte, 1)
	mu.Lock()
	id := hostStart(unsafe.Pointer(unsafe.SliceData(opBytes)), uint32(len(opBytes)),
		unsafe.Pointer(unsafe.SliceData(args)), uint32(len(args)))
	waiters[id] = reply
	mu.Unlock()
	return <-reply
}

// quick runs an op that never waits (service.ready, service.reply)
// synchronously, saving the completion round trip.
func quick(op string, args []byte) {
	opBytes := []byte(op)
	n := hostCall(unsafe.Pointer(unsafe.SliceData(opBytes)), uint32(len(opBytes)),
		unsafe.Pointer(unsafe.SliceData(args)), uint32(len(args)))
	if n > 0 {
		reply := make([]byte, n)
		hostReply(unsafe.Pointer(&reply[0]))
	}
}

// pump waits on the doorbell and hands each completion to its caller.
func pump(doorbell *os.File) {
	var ring [8]byte
	var pairs [2 * 64]uint32
	for {
		if _, err := doorbell.Read(ring[:]); err != nil {
			panic("dynapp service: reading " + doorbellPath + ": " + err.Error())
		}
		for {
			mu.Lock()
			n := hostDone(unsafe.Pointer(&pairs[0]), 64)
			for i := uint32(0); i < n; i++ {
				id, size := pairs[2*i], pairs[2*i+1]
				data := make([]byte, size)
				hostResult(id, unsafe.Pointer(unsafe.SliceData(data)))
				if waiter := waiters[id]; waiter != nil {
					delete(waiters, id)
					waiter <- data
				}
			}
			mu.Unlock()
			if n == 0 {
				break
			}
		}
	}
}

//go:wasmexport dynapp_serve
func serve() {
	doorbell, err := os.OpenFile(doorbellPath, os.O_RDONLY, 0)
	if err != nil {
		panic("dynapp service: " + err.Error() + " (declare \"service\": true in app.json)")
	}
	go pump(doorbell)
	rt.SetAsync(call)
	quick("service.ready", []byte("{}"))
	next := []byte("{}")
	for {
		event := call("service.next", next)
		for len(event) >= frameHeaderSize && event[0] == frameMarker {
			// The agent may answer a frame's reply with the next queued
			// event, so a run of SQL function calls skips the doorbell.
			event = serveFrame(event)
		}
		if event == nil {
			continue
		}
		id, input, ok := parseEvent(event)
		if !ok {
			// Busy or shutting down; the agent ends the runtime when it
			// is closing.
			time.Sleep(10 * time.Millisecond)
			continue
		}
		dispatchEvent(id, input)
	}
}

// Events run on pooled goroutines. A fresh goroutine starts with a small
// stack and grows it (copying) through the JSON decoding of every call,
// which costs about half again a trivial handler's time; a reused
// goroutine keeps its grown stack. At most maxIdleWorkers wait for work;
// a burst beyond that gets new goroutines that exit afterwards.
const maxIdleWorkers = 16

type job struct {
	id    uint64
	input []byte
}

var (
	jobs        = make(chan job)
	poolMu      sync.Mutex
	idleWorkers int
)

func dispatchEvent(id uint64, input []byte) {
	select {
	case jobs <- job{id, input}:
	default:
		go worker(job{id, input})
	}
}

func worker(next job) {
	for {
		handle(next.id, next.input)
		poolMu.Lock()
		if idleWorkers >= maxIdleWorkers {
			poolMu.Unlock()
			return
		}
		idleWorkers++
		poolMu.Unlock()
		next = <-jobs
		poolMu.Lock()
		idleWorkers--
		poolMu.Unlock()
	}
}

// handle runs one event through the registered server and answers it.
func handle(id uint64, input []byte) {
	var envelope []byte
	if kind, body, ok := splitCall(input); ok && rt.Handler(kind) != nil {
		envelope = rt.DispatchKind(rt.Handler(kind), body)
	} else {
		envelope = rt.Dispatch(input)
	}
	message := make([]byte, 0, len(envelope)+32)
	message = append(message, `{"id":`...)
	message = strconv.AppendUint(message, id, 10)
	message = append(message, `,"reply":`...)
	message = append(message, envelope...)
	message = append(message, '}')
	quick("service.reply", message)
}
