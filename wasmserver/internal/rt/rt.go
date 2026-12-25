// Package rt links package wasmserver with its optional service-mode
// runtime (package wasmserver/service) without widening wasmserver's
// public API.
package rt

import (
	"sync"
	"sync/atomic"
)

// Transport carries one host call: op and JSON args in, the host's JSON
// reply out.
type Transport func(op string, args []byte) []byte

var async atomic.Pointer[Transport]

// SetAsync routes every host call through t (service mode). Calls made
// before it is set use the synchronous transport.
func SetAsync(t Transport) { async.Store(&t) }

// Async returns the service-mode transport, or nil.
func Async() Transport {
	if t := async.Load(); t != nil {
		return *t
	}
	return nil
}

// Dispatch runs one agent call ({"kind","input"}) against the registered
// server and returns the reply envelope. Set by package wasmserver.
var Dispatch func(input []byte) []byte

// KindHandler answers one agent call of a kind package wasmserver does not
// handle itself (for example "sqlfn", registered by package sqldriver)
// with the JSON of its result.
type KindHandler func(input []byte) ([]byte, error)

var kinds sync.Map // kind → KindHandler

// HandleKind registers fn for calls of kind.
func HandleKind(kind string, fn KindHandler) { kinds.Store(kind, fn) }

// Handler returns the handler registered for kind, or nil.
func Handler(kind string) KindHandler {
	if fn, ok := kinds.Load(kind); ok {
		return fn.(KindHandler)
	}
	return nil
}

// DispatchKind runs handler on input and returns the reply envelope
// without decoding the call twice. Set by package wasmserver.
var DispatchKind func(handler KindHandler, input []byte) []byte

// FrameHandler answers one binary event frame (see the agent's
// shellagent/hosted/db_functions_frame.go): payload in, reply appended to
// out and returned. payload is not reused after the call.
type FrameHandler func(payload, out []byte) []byte

var frames [256]atomic.Pointer[FrameHandler]

// HandleFrames registers fn for frames of kind.
func HandleFrames(kind byte, fn FrameHandler) { frames[kind].Store(&fn) }

// Frames returns the handler for frames of kind, or nil.
func Frames(kind byte) FrameHandler {
	if fn := frames[kind].Load(); fn != nil {
		return *fn
	}
	return nil
}
