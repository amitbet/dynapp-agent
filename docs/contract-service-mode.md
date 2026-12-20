# Service mode for Wasm servers (`"service": true`)

Contract text for the hosted-server documentation (capability
`wasm.service`). The agent side is `shellagent/hosted/service_*.go`; the
Go SDK side is `wasmserver/service`.

## Manifest

```json
"server": {
  "runtime": "wasm",
  "entry": "server.wasm",
  "service": true,
  "requires": ["wasm.service"],
  "provides": [ … ],
  "permissions": [ … ]
}
```

- `service` is a boolean and requires `"runtime": "wasm"`.
- It cannot be combined with `isolatedJobs` (jobs already run concurrently
  with requests in service mode).
- Turning service mode on in an update pauses automatic updates for owner
  review, because the code then keeps running between requests. Turning
  it off updates automatically.
- List `wasm.service` in `requires`. Agents that predate service mode
  ignore the `service` field and would run the module per call.

## What the server gets

Without service mode, the agent calls the module once per request, hook or
event, one at a time; goroutines run only inside a call. With service mode:

- **One long-running instance.** The agent starts the module once and keeps
  it running until the server stops, the runtime is restarted after a
  failure, or the agent exits.
- **Concurrent events.** Requests, hooks (`onInstall`, `onStart`, `onJob`,
  `onTick`), WebSocket events and assistant calls are delivered as events
  and handled concurrently. Up to 64 events are in flight; further calls
  wait for a free slot.
- **Background work.** Goroutines, tickers and timers started in `init`,
  `onStart` or a handler keep running between requests.
- **Parallel host calls.** A host call blocks only the goroutine that made
  it. Up to 32 host operations execute on the host at once and 256 may be
  in flight; beyond that a call fails at once with code `Busy`. Statements
  on the default database connection (`db.exec`/`db.query` without a
  connection handle) still run one at a time.
- **Idle costs nothing.** With no work and no timer due, the instance
  sleeps until a host call completes, a timer fires or an event arrives.

## Limits and failures

- **Execution budget.** Guest code may run for the call budget (10 s by
  default) between yields: a host call, or the runtime going idle. Each
  yield restarts the budget. There is no wall clock on the instance as a
  whole. Code that computes for longer without yielding stops the runtime.
  Go servers call `wasmserver.Yield()` inside long CPU-bound loops (index
  builds, large file parses): it makes a cheap host call at most once a
  second and is a no-op in native builds. WASI file I/O is not a yield.
- **Reply deadline.** Each event must be answered within 3 minutes. A
  missed deadline fails that event only (HTTP 504 for a request); the
  runtime keeps running, and a late reply is discarded.
- **Crashes.** If the instance traps (for example an unrecovered panic in
  a background goroutine), its serve loop returns, or the execution budget
  is exceeded, every event in flight fails (HTTP 502, or 504 for the
  budget), and the agent restarts the runtime: it starts a fresh instance
  and runs `onStart` again. Memory, goroutines and in-flight work of the
  old instance are gone. The usual crash-loop rule applies: repeated
  failures within a short window stop the server until it is restarted.
- **Memory.** `server.memoryMB` applies to the single instance, which now
  holds the state of every concurrent request.

## Writing a service-mode server in Go

```go
import (
	"github.com/amitbet/dynapp-agent/wasmserver"
	_ "github.com/amitbet/dynapp-agent/wasmserver/service"
)
```

Build as usual (`GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared`).
The blank import adds service mode to the module; without
`"service": true` the same module runs in the default per-call mode.

- **Handlers must be goroutine-safe.** Several run at the same time.
  Protect shared maps, caches and counters with `sync.Mutex`,
  `sync/atomic` or channels.
- Start long-running loops in `OnStart` (it runs again after a restart).
  Recover panics in background goroutines you want to survive.
- Avoid explicit transactions on the default database connection from
  concurrent handlers: statements from different handlers can interleave
  between `BEGIN` and `COMMIT`. Use a dedicated connection handle for
  transactions.
- `Server.ParallelGET` is ignored in service mode; the single instance
  already serves reads concurrently.
- Host calls made from `init` (before the agent starts the serve loop) are
  synchronous and block the instance; keep them short.

## Wire protocol (for other SDKs)

The module exports `_initialize` and `dynapp_serve()`. It imports, from
module `dynapp` (all `i32`), the ABI v1 functions plus:

| Import | Meaning |
| --- | --- |
| `host_start(op, opLen, args, argsLen) -> id` | start host op; returns an id > 0 at once |
| `host_done(ptr, max) -> n` | write up to `max` completed `(id u32, len u32)` pairs (little-endian) |
| `host_result(id, ptr)` | copy the completed reply for `id` (`len` bytes) to `ptr`; the reply is then freed |

Replies have the `host_call` format, `{"result": …}` or
`{"error": {"code", "message"}}`.

The agent mounts a read-only device at `/dynapp/events`. Opened
non-blocking, a read returns one byte while at least one completion has
not been taken with `host_done`, and `EAGAIN` otherwise. The agent's WASI
`poll_oneoff` blocks on an `fd_read` subscription until that is true, or
until the earliest relative clock subscription is due. Absolute clock
subscriptions are not supported (`ENOTSUP`); `fd_write` subscriptions are
acknowledged at once with `ENOTSUP`.

`dynapp_serve()` must not return. It:

1. opens `/dynapp/events` and starts draining completions whenever it is
   readable (`host_done`, then `host_result` for each);
2. starts op `service.ready` `{}` (the agent waits up to 10 s for it);
3. keeps one `service.next` `{}` outstanding. Its completion is
   `{"result": {"id": N, "kind": K, "input": I}}`, with `K` and `I` as in
   ABI v1;
4. answers each event with `service.reply` `{"id": N, "reply": R}`, where
   `R` is the ABI v1 reply envelope (`{"ok": true, "result": …}` or
   `{"ok": false, "error": {…}}`).

`host_call` keeps working (synchronously) in service mode, including for
`service.ready` and `service.reply`; `service.next` must be started with
`host_start`. `input_len`, `input_read` and `output_write` trap in service
mode. Agents with service mode also provide `host_start`, `host_done` and
`host_result` to modules running per call, where they trap if called, so
one module can serve both modes.
