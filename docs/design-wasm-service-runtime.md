# Design: long-running Go/Wasm servers (service mode) and supporting capabilities

Status: in progress on branch `wasm-service-runtime`. This is the shared
contract for the parallel work. When a part lands, move its text into
`docs/hosted-servers.md` (this repo) and the contract in the dynapp repo
(`docs/hosted-servers.md`), then delete it here.

Driver: porting Home Images (a Go photo server with background goroutine
loops, database/sql over three SQLite files, a Windows file watcher and a
parallel ML pipeline) without forking its code. Every feature below must be
generic: no app names, paths or behaviour in the agent.

Rules for all parts:

- Generic capabilities, named by what they do. Document each in
  `docs/hosted-servers.md` and `wasmserver/README.md`.
- Each new manifest field that widens access pauses automatic updates
  (`Spec.covers` and friends).
- Each part adds a `server.requires` capability token and lists it in
  `Manager.RuntimeInfo` (`compatibility.go`).
- Focused tests next to the code; `go test ./shellagent/hosted/... ./wasmserver/...`
  stays green and fast.
- Put new code in new files where possible; keep edits to shared files
  (`hostapi.go` `run` switch, `manifest.go` `parsePermission`) small, so the
  parts merge cleanly.

## A. Service mode (`"service": true`, capability `wasm.service`)

Today a Wasm server is a reactor called once per agent call, serialized,
with a 10 s execution budget and 3 min wall clock per call. Goroutines only
run inside a call and every host call blocks the whole instance.

Service mode keeps one instance running for the life of the server:

- Manifest: `server.service: true` (requires `runtime: "wasm"`).
- The module exports `dynapp_serve()` (besides `_initialize`). The agent
  calls it once on a dedicated goroutine; it returns only when the runtime
  is closed. Returning early or trapping is a crash (restart and crash-loop
  rules as today).
- Every agent call (`check`, `handle`, `hook`, `ws`, `assistant`, `tool`,
  `prepare`, `complete`) becomes an event delivered to the running guest.
  The guest handles events concurrently (the Go SDK runs each in its own
  goroutine) and replies with `service.reply`.
- Host calls are asynchronous: `host_start` returns an id immediately; the
  op runs on a host goroutine; completion rings a doorbell.
- The doorbell is a WASI character device at `/dynapp/events`, opened
  non-blocking. The agent replaces WASI `poll_oneoff` so the guest
  runtime's idle poll (Go's netpoll) blocks until the doorbell rings or the
  earliest guest timer is due. Goroutines, timers, channels and blocking
  style code keep working; many host ops run in parallel.
- Watchdog: guest execution time between yields (host calls, `poll_oneoff`)
  is capped by the call budget (default 10 s); each yield restarts the
  budget. There is no wall clock on `dynapp_serve`. Each event still has a
  3 min reply deadline; a missed deadline fails that event only.
- Limits: 64 events in flight, 256 async ops outstanding per instance.
  An op is outstanding from `host_start` until the guest collects its
  reply with `host_result`, so completed replies the guest has not taken
  count too. While uncollected replies hold more than 64 MiB, new ops
  complete at once with code `Busy`. A guest that leaves more than 4096
  ids uncollected (Busy ones included) traps.

ABI additions (module `dynapp`, all i32):

| Import | Meaning |
| --- | --- |
| `host_start(op, opLen, args, argsLen) -> id` | start host op; id > 0 |
| `host_done(ptr, max) -> n` | write up to `max` completed `(id u32, len u32)` pairs |
| `host_result(id, ptr)` | copy the completed reply for `id` (then freed) |

Events are the completions of `service.next` ops (args `{}`): the reply is
`{"result": {"id": N, "kind": K, "input": I}}`. The guest keeps one
`service.next` outstanding. `service.reply {id, reply}` (reply is the v1
envelope `{"ok":…}`) answers an event. `service.ready {}` tells the agent the
guest is listening (Start waits for it, budget 10 s).

Host op concurrency: ops run on goroutines. Ops that touch shared
per-server state without their own locks run under one serial mutex
(`ws.*`, `config.get`, `net.download*`, `blobs.zip`, `media.stopTranscode`,
`media.indexKeyframes`, `media.remuxPlan`, and `db.*` without a `conn`).
Everything else runs in parallel.

`fs.watch` and `service.next` are long-polls: they complete when there is
something to deliver.

## B. Database v2 (capability `db.v2`)

1. Named databases. `server.store` may declare
   `"databases": ["catalog", "curation"]` (≤ 8 names, `^[a-z][a-z0-9_]{0,31}$`,
   not `main` or `temp`). Each is the file `data/databases/<name>.sqlite`.
2. Connection handles. `db.open {main?, attach?, readOnly?}` → `{conn}`.
   `main` names a declared database (default: the classic `db.sqlite`);
   `attach` lists declared databases (or `"main"` for `db.sqlite`), attached
   under their own names; `readOnly` opens every file with SQLite's
read-only flag (`mode=ro`). After the
   host attaches, `SQLITE_LIMIT_ATTACHED` is lowered to the attached count,
   so SQL can never `ATTACH` or `VACUUM INTO` anything else. `db.close
   {conn}`. At most 16 handles per instance; all close when the runtime
   restarts (rolling back open transactions).
3. `db.exec` / `db.query` take an optional `conn`. Without it they use the
   default connection exactly as before.
4. Typed values. `db.query {…, typed: true}` returns
   `{columns: [...], rows: [[...]], cursor?}`. Values: `null`, integers as
   JSON integers, floats as JSON numbers that always contain `.` or `e`,
   text as strings, blobs as `{"b": base64}`, times (columns the driver
   returns as time) as `{"t": RFC3339Nano}`. Params accept the same forms
   (`{"b": …}`, `{"t": …}`) besides strings, numbers, booleans and null;
   a number without `.`/`e` binds as int64.
5. Cursors. A typed query returns at most `pageRows` rows (default 1000,
   ≤ 10000) and at most ~4 MiB; if more remain it returns `cursor`.
   `db.next {cursor}` → `{rows, cursor?}`; `db.closeCursor {cursor}`.
   Cursors close with their connection.
6. Go SDK: package `github.com/amitbet/dynapp-agent/wasmserver/sqldriver`
   registers database/sql driver `"dynapp"`. DSN: `"main"` or
   `"<db>?attach=a,b&mode=ro"`. Every `driver.Conn` is a `db.open` handle;
   transactions are `BEGIN`/`COMMIT`/`ROLLBACK` on that handle.
7. Import: `dynapp-shell-agent hosted import-db <storeId> <name|main> <file>`
   copies an SQLite file into a stopped server's data folder (VACUUM INTO,
   then `PRAGMA quick_check`), refusing undeclared names.

## C. Read-only WASI mounts of owner folders (capability `fs.wasi`)

With `server.files` and the Wasm runtime, each existing root folder is
mounted read-only into the guest's WASI filesystem, so `os.Open`,
`os.ReadDir`, `filepath.WalkDir` and friends work on it directly (no JSON,
no base64). Guest path = the host path in slash form; on Windows
`C:\Photos` mounts at `/c/Photos`. `fs.roots` also returns `guestPath`.

The mount is an `experimental/sys.FS` backed by `os.Root` (no escapes
through symlinks or `..`), with the same Windows path refusals as `fs.*`.
Writes, renames and deletes fail with `EROFS`. A change to the owner's
folder list restarts the runtime so the mounts follow it.

## D. File watching (`server.files` `"watch": true`, capability `fs.watch`)

The agent watches the roots recursively with the platform's native
mechanism (Windows `ReadDirectoryChangesW`, macOS FSEvents, Linux inotify)
and coalesces bursts (≈250 ms). Delivery:

- service mode: long-poll op `fs.watch {}` →
  `{changes: [{path, op}], overflow?: [root]}`, `op` ∈ create, write,
  remove, rename. `overflow` means events were lost under that root:
  rescan it.
- call mode: hook `onFsChange` with the same object.

Paths are host paths (as `fs.*` uses). The Go SDK exposes
`FS.Watch(ctx) <-chan WatchBatch`.

## E. Owner-configured network origins (capability `net.ownerOrigins`)

`server.net` may name `configKeys: ["mlUrl"]`: `string` config fields with
no default, set by the machine owner. The URL each holds becomes an allowed
destination prefix (like a `connect` entry). Plain `http://` is allowed for
these only when the destination is private: a loopback, RFC 1918, CGNAT,
link-local or ULA IP literal, or a `.local`, `.lan`, `.home.arpa`,
`.internal` or single-label host name; and every dial of such an `http`
request must connect to a private address (DNS rebinding guard).
`connect` may then be empty.

Go SDK: `wasmserver.HTTPTransport` (an `http.RoundTripper` over
`net.request`) so `http.Client` code works unchanged.

## F. Go SDK `net/http` adapter

`wasmserver.HTTPHandler(h http.Handler)` returns a `Handle` func that runs
an ordinary `http.Handler`. `wasmserver.ServeFile(w, r, hostPath)` and
`wasmserver.ServeBlob(w, r, key, contentType)` mark the response to be
streamed by the host (Range, conditional requests) instead of copying
bytes through the guest.
