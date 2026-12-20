// Package service runs a wasmserver server in service mode: one
// long-running instance that handles every request concurrently, with
// asynchronous host calls. Import it for its side effect next to
// wasmserver and declare "service": true in app.json:
//
//	import (
//		"github.com/amitbet/dynapp-agent/wasmserver"
//		_ "github.com/amitbet/dynapp-agent/wasmserver/service"
//	)
//
//	"server": { "runtime": "wasm", "service": true, "requires": ["wasm.service"], … }
//
// The import exports dynapp_serve, which the agent calls once on start.
// It opens the /dynapp/events doorbell, starts a pump goroutine that
// delivers completed host calls, switches every host call (wasmserver.DB,
// Net, Blobs, Call, …) to the asynchronous ABI, reports service.ready and
// then runs each event (request, hook, tick, WebSocket event, assistant
// call) through the registered Server in its own goroutine.
//
// What changes compared with the default (per-call) mode:
//
//   - Handlers run concurrently. Everything they share (package-level
//     maps, caches, counters) must be goroutine-safe: use sync.Mutex,
//     sync/atomic or channels.
//   - Goroutines, tickers and timers started in init, OnStart or a
//     handler keep running between requests, for the life of the
//     runtime. Background loops are fine; a panic in one that is not
//     recovered crashes the runtime, which the agent then restarts.
//   - A host call blocks only the calling goroutine; others keep running,
//     and up to 32 host operations execute in parallel on the host.
//   - The 10 s execution budget applies to guest execution between
//     yields (host calls, or the runtime idling with nothing to run),
//     not to a whole request. A goroutine that computes for 10 s without
//     a host call or blocking operation stops the runtime.
//   - Each request still has a 3 minute reply deadline; missing it fails
//     only that request.
//
// Without "service": true the same module runs in the default mode and
// this package does nothing. Host calls made before dynapp_serve runs
// (in init) use the synchronous ABI.
//
// Outside wasip1 (native tests) the package is empty; use
// wasmserver.TestHost and wasmserver.Dispatch as usual.
package service

import _ "github.com/amitbet/dynapp-agent/wasmserver"
