//go:build wasip1

package service

import (
	"bytes"
	"fmt"
	"unsafe"

	"github.com/amitbet/dynapp-agent/wasmserver/internal/rt"
)

// inFrame is set while serveFrame runs a frame handler on the event loop.
// Frame handlers (SQL functions) must compute from their arguments only,
// so no other goroutine runs meanwhile unless the handler blocks.
var inFrame bool

var errInFrame = []byte(`{"error":{"code":"InvalidState","message":"host calls are not allowed inside a SQL function: compute from the arguments only"}}`)

// frameOut is the reply buffer of serveFrame; only the event loop uses it,
// and the host copies the reply before quick returns.
var frameOut = make([]byte, 0, 16<<10)

// serveFrame answers a binary event inline on the event loop: frames carry
// small, CPU-only calls (SQL functions) for which handing off to a worker
// goroutine costs more than the call. It returns the next event if the
// agent had one ready, or nil.
func serveFrame(event []byte) []byte {
	out := append(frameOut[:0], event[2:frameHeaderSize]...) // the id
	handler := rt.Frames(event[1])
	if handler == nil {
		out = append(out, 1)
		out = append(out, fmt.Sprintf("this server has no handler for frame kind %d", event[1])...)
	} else {
		inFrame = true
		out = runFrame(handler, event[frameHeaderSize:], out)
		inFrame = false
	}
	next := quickReply("service.frame", out)
	if cap(out) <= 1<<20 {
		frameOut = out[:0]
	}
	if len(next) == 0 || next[0] == '{' && !bytes.HasPrefix(next, []byte(`{"result":{`)) {
		return nil // {"result":null}: nothing queued (or an error)
	}
	return next
}

// quickReply is quick returning the host's reply.
func quickReply(op string, args []byte) []byte {
	opBytes := []byte(op)
	n := hostCall(unsafe.Pointer(unsafe.SliceData(opBytes)), uint32(len(opBytes)),
		unsafe.Pointer(unsafe.SliceData(args)), uint32(len(args)))
	if n == 0 {
		return nil
	}
	reply := make([]byte, n)
	hostReply(unsafe.Pointer(&reply[0]))
	return reply
}

func runFrame(handler rt.FrameHandler, payload, out []byte) (reply []byte) {
	idOnly := out[:8]
	defer func() {
		if recovered := recover(); recovered != nil {
			reply = append(append(idOnly, 1), fmt.Sprint("panic: ", recovered)...)
		}
	}()
	return handler(payload, out)
}
