package hosted

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// Binary frames for SQL function callbacks.
//
// A function called once per row makes its round trip the cost of the
// statement, and JSON (base64 BLOBs in, escaped text out) encoded and
// decoded inside Wasm dominated it. A guest SDK that understands frames
// opts in per connection with db.open {functionWire: "frames1"}; other
// guests keep the JSON "sqlfn" event. The wire is internal to the agent
// and the Go SDK (wasmserver/service, wasmserver/sqldriver); servers see
// the same functions either way.
//
// Event (the service.next result instead of {"result":{…}}):
//
//	0x00  kind(1 = SQL function)  id(u64 LE)  payload
//
// SQL function payload: nameLen(u8) name argc(u8) value×argc.
// Value: tag(u8) then 0 null; 1 int64 (8 bytes LE); 2 float64 (8 bytes,
// IEEE bits LE); 3 text, 4 blob (u32 LE length, bytes).
//
// Reply: the guest calls host op service.frame with id(u64 LE) followed by
// status(u8): 0 and one value, or 1 and a UTF-8 error message.

const (
	sqlFunctionWireFrames = "frames1"

	frameMarker          = 0x00
	frameKindSQLFunction = 1
	frameHeaderSize      = 10

	frameNull  = 0
	frameInt   = 1
	frameFloat = 2
	frameText  = 3
	frameBlob  = 4
)

// sqlFunctionFrameCaller delivers a framed call: frame starts with
// frameHeaderSize bytes for the caller to fill; the result is the reply
// after the id.
type sqlFunctionFrameCaller interface {
	callSQLFunctionFrame(frame []byte) ([]byte, error)
}

func checkSQLFunctionWire(wire string, caller sqlFunctionCaller) error {
	switch wire {
	case "":
		return nil
	case sqlFunctionWireFrames:
		if _, ok := caller.(sqlFunctionFrameCaller); ok {
			return nil
		}
	}
	return invalid("functionWire %q is not supported by this agent (it supports %q, or omit it for JSON events)", wire, sqlFunctionWireFrames)
}

var framePool = sync.Pool{New: func() any { b := make([]byte, 0, 4096); return &b }}

// callSQLFunctionFrame is the trampoline's framed path.
func callSQLFunctionFrame(tls *libc.TLS, ctx uintptr, argc int32, argv uintptr, binding *sqlFunctionBinding) {
	caller, _ := binding.caller.(sqlFunctionFrameCaller)
	if caller == nil {
		setSQLError(tls, ctx, binding.name+": the runtime does not take framed calls")
		return
	}
	pooled := framePool.Get().(*[]byte)
	frame := (*pooled)[:frameHeaderSize]
	frame = append(frame, byte(len(binding.name)))
	frame = append(frame, binding.name...)
	frame = append(frame, byte(argc))
	pointerSize := unsafe.Sizeof(uintptr(0))
	for i := 0; i < int(argc); i++ {
		value := *(*uintptr)(cPointer(argv + uintptr(i)*pointerSize))
		switch sqlite3.Xsqlite3_value_type(tls, value) {
		case sqlite3.SQLITE_INTEGER:
			frame = append(frame, frameInt)
			frame = binary.LittleEndian.AppendUint64(frame, uint64(sqlite3.Xsqlite3_value_int64(tls, value)))
		case sqlite3.SQLITE_FLOAT:
			frame = append(frame, frameFloat)
			frame = binary.LittleEndian.AppendUint64(frame, math.Float64bits(sqlite3.Xsqlite3_value_double(tls, value)))
		case sqlite3.SQLITE_TEXT:
			p := sqlite3.Xsqlite3_value_text(tls, value)
			n := sqlite3.Xsqlite3_value_bytes(tls, value)
			frame = append(frame, frameText)
			frame = appendFrameBytes(frame, p, n)
		case sqlite3.SQLITE_BLOB:
			n := sqlite3.Xsqlite3_value_bytes(tls, value)
			p := sqlite3.Xsqlite3_value_blob(tls, value)
			frame = append(frame, frameBlob)
			frame = appendFrameBytes(frame, p, n)
		default:
			frame = append(frame, frameNull)
		}
	}
	reply, err := caller.callSQLFunctionFrame(frame)
	if err == nil {
		// The guest has read the frame; it can be reused. (On error it may
		// still be queued.)
		*pooled = frame
		framePool.Put(pooled)
	}
	if err != nil {
		setSQLError(tls, ctx, binding.name+": "+err.Error())
		return
	}
	if err := setFrameResult(tls, ctx, reply); err != nil {
		setSQLError(tls, ctx, binding.name+": "+err.Error())
	}
}

func appendFrameBytes(frame []byte, p uintptr, n int32) []byte {
	if p == 0 || n <= 0 {
		return binary.LittleEndian.AppendUint32(frame, 0)
	}
	frame = binary.LittleEndian.AppendUint32(frame, uint32(n))
	return append(frame, unsafe.Slice((*byte)(cPointer(p)), int(n))...)
}

var errFrameReply = errors.New("the function's reply is malformed")

// setFrameResult applies a reply (status, then a value or a message).
func setFrameResult(tls *libc.TLS, ctx uintptr, reply []byte) error {
	if len(reply) < 1 {
		return errFrameReply
	}
	if reply[0] == 1 {
		return errors.New(string(reply[1:]))
	}
	if reply[0] != 0 || len(reply) < 2 {
		return errFrameReply
	}
	tag, body := reply[1], reply[2:]
	switch tag {
	case frameNull:
		sqlite3.Xsqlite3_result_null(tls, ctx)
	case frameInt, frameFloat:
		if len(body) != 8 {
			return errFrameReply
		}
		bits := binary.LittleEndian.Uint64(body)
		if tag == frameInt {
			sqlite3.Xsqlite3_result_int64(tls, ctx, int64(bits))
		} else {
			sqlite3.Xsqlite3_result_double(tls, ctx, math.Float64frombits(bits))
		}
	case frameText, frameBlob:
		if len(body) < 4 || uint64(binary.LittleEndian.Uint32(body)) != uint64(len(body)-4) {
			return errFrameReply
		}
		data := body[4:]
		if len(data) > maxBlobBytes {
			return errors.New("the function result is too large")
		}
		if tag == frameBlob {
			setSQLResult(tls, ctx, data)
		} else {
			setSQLResult(tls, ctx, unsafe.String(unsafe.SliceData(data), len(data)))
		}
	default:
		return errFrameReply
	}
	return nil
}

// callSQLFunctionFrame delivers a framed SQL function event and waits for
// the reply.
func (inst *serviceInstance) callSQLFunctionFrame(frame []byte) ([]byte, error) {
	if inst.isDead() {
		return nil, inst.lostError()
	}
	inst.mu.Lock()
	inst.eventSeq++
	id := inst.eventSeq
	inst.mu.Unlock()
	frame[0], frame[1] = frameMarker, frameKindSQLFunction
	binary.LittleEndian.PutUint64(frame[2:frameHeaderSize], id)
	if missed := inst.frameMissAt.Swap(0); missed != 0 {
		// frameReply gave up waiting for this frame; learn how long it
		// would have had to wait.
		inst.frameSpin.observe(time.Duration(time.Now().UnixNano() - missed))
	}
	return inst.awaitSQLFunction(id, frame)
}

// frameReply answers a framed event: args are id (u64 LE) and the reply.
// With takeNext (the synchronous host_call), it then waits up to
// sqlFunctionSpin for the next queued event and returns it in place of
// {"result":null}: a statement calling a function per row sends the next
// call within microseconds, and handing it over here skips the doorbell
// and the guest's idle wait. The guest's thread spins meanwhile (outside
// its CPU budget, like any host call), for a time adaptiveSpin sizes from
// the previous gap between frames.
func (inst *serviceInstance) frameReply(args []byte, takeNext bool) string {
	if len(args) < 8 {
		return encodeReply(nil, invalid("service.frame takes an id and a reply"))
	}
	id := binary.LittleEndian.Uint64(args)
	inst.mu.Lock()
	ev := inst.pending[id]
	delete(inst.pending, id)
	inst.mu.Unlock()
	if ev == nil {
		return encodeReply(nil, &hostError{Code: "NotFound", Message: fmt.Sprintf("no event %d is waiting for this reply", id)})
	}
	ev.reply <- args[8:]
	if takeNext {
		start := time.Now()
		for spinUntil := start.Add(inst.frameSpin.budget()); time.Now().Before(spinUntil) && !inst.isDead(); {
			inst.mu.Lock()
			if len(inst.queue) > 0 {
				next := inst.queue[0]
				inst.queue = inst.queue[1:]
				inst.mu.Unlock()
				inst.frameSpin.observe(time.Since(start))
				return string(next.message)
			}
			inst.mu.Unlock()
			runtime.Gosched()
		}
		// Measured from here when the next frame arrives (a wait longer
		// than this spin counts as long).
		inst.frameMissAt.Store(start.UnixNano())
	}
	return `{"result":null}`
}

var _ sqlFunctionFrameCaller = (*serviceInstance)(nil)
