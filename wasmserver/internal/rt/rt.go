// Package rt links package wasmserver with its optional service-mode
// runtime (package wasmserver/service) without widening wasmserver's
// public API.
package rt

import "sync/atomic"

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
