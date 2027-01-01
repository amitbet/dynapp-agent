# wasmserver

`github.com/amitbet/dynapp-agent/wasmserver` writes hosted DynApp servers in
Go. The agent installs the package from Dyner and runs the module in its
Wasm sandbox (see "Wasm servers" in [docs/hosted-servers.md](../docs/hosted-servers.md)).
It is its own Go module and uses only the standard library.

```go
package main

import "github.com/amitbet/dynapp-agent/wasmserver"

func init() {
	wasmserver.Serve(&wasmserver.Server{
		Handle: func(req *wasmserver.Request, ctx *wasmserver.Context) (*wasmserver.Response, error) {
			rows, err := wasmserver.DB.Query(`SELECT text FROM notes WHERE owner = ?`, ctx.User.Sub)
			if err != nil {
				return nil, err
			}
			return wasmserver.JSON(200, map[string]any{"notes": rows}), nil
		},
	})
}

// A reactor never runs main; register from init.
func main() {}
```

Build a WASI preview 1 reactor and put it in the package's `content/`:

```sh
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o content/server.wasm .
```

```json
"server": { "runtime": "wasm", "entry": "server.wasm", "provides": [{ "api": "you/notes", "v": 1 }], "permissions": [ … ] }
```

- `Server.Handle` answers every authenticated request; `OnInstall`,
  `OnStart` and `Assistant` (MCP tools, needs `server.agent`) are optional.
- Host APIs: `DB` (or `database/sql` via `sqldriver`, below), `Blobs`, `Secrets`, `Net`, `Config`, `Log`, `UUID`, and
  `Call(op, args, &result)` for the rest (`crypto.*`, `randomBase64`). Each
  needs its `server.permissions` entry; a missing one fails with
  `*Error{Code: "PermissionDenied"}`.
- Use package `native` instead of `crypto/*`, `hash/crc32` and `compress/*`
  for hashing, AES-GCM, signature checks and (de)compression: the agent does
  the work at native speed. It needs `"requires": ["native.v1"]`.
- Return `*wasmserver.Error` to report a code. A panic becomes a `Panic`
  error and does not restart the runtime; a call over its 10 s budget does.
- Package-level state survives between calls until the runtime restarts.
  Calls are serialized; don't start goroutines that must outlive a call
  (or use service mode, below).
  `net/http` and the filesystem are not available: use `Net` and `DB`/`Blobs`.

  Calls are serialized; don't start goroutines that must outlive a call.
  Sockets and the filesystem are not available: use `Net` (or
  `HTTPTransport`, below) and `DB`/`Blobs`.

Unit-test handlers natively: set `wasmserver.TestHost` to fake host calls
and call `wasmserver.Dispatch(kind, input)`. [example](example/main.go) is a
complete server that the agent's tests build and run.

## Background work and assistant turns

Declare `server.jobs` and set `Server.OnJob` to run a short batch at startup.
Return a delay in milliseconds, or zero to finish. Save progress and the
next due date in DB. Restarting the agent calls the hook again. For a large
HTTPS source also declare `server.net` with allowed destinations and
`server.blobs`. Use `Net.Download(url, key, maxBytes)`, check
`Net.DownloadStatus()` on later calls, then use `Blobs.Read` or `Blobs.Zip`.
Commit a batch and its cursor in the same transaction before returning.

With `server.agent`, declare `Assistant.Skills` and use `Assistant.Prepare`
to select a model, effort, schema and private image keys. Resolve each
client reference against `ctx.User.Sub` first. `ctx.Turn` also accompanies
tool calls and `Assistant.Complete`, where the server can validate and store
the reply. For POST-triggered analysis, declare `server.agent.submit` and
return a response with `Submit: &wasmserver.Submission{SessionID: id,
Message: map[string]any{"requestId": key, "text": prompt}}`. The agent
checks session ownership and returns the queued run. See the
[hosted contract](https://github.com/amitbet/dynapp/blob/main/docs/hosted-servers.md)
for wire formats and limits.

For a binary download, check the caller's access to the record before reading
its blob. Use `encoded, err := wasmserver.Blobs.GetBase64(key)` and return
`&wasmserver.Response{Status: 200, BodyBase64: encoded}` with the appropriate
headers. Handle errors and a nil result (missing blob) first. This uses the
existing server.blobs permission and keeps the encoded bytes intact.

## database/sql (`db.v2`)

Package `sqldriver` registers the `database/sql` driver `"dynapp"` on the
agent's SQLite, so code written for `database/sql` + SQLite runs unchanged
apart from the driver name and DSN. Declare extra database files on
`server.store` and require the capability:

```json
"requires": ["db.v2"],
"permissions": [{ "permission": "server.store", "reason": "…", "databases": ["catalog", "curation", "ai"] }]
```

```go
import (
	"database/sql"

	_ "github.com/amitbet/dynapp-agent/wasmserver/sqldriver"
)

catalog, err := sql.Open("dynapp", "catalog?attach=curation")
reader, err := sql.Open("dynapp", "catalog?attach=curation&mode=ro") // PRAGMA query_only=ON
ai, err := sql.Open("dynapp", "ai?attach=catalog,curation")
catalog.SetMaxOpenConns(4) // every connection is a host handle; 16 per server
```

- DSN: `main` (the classic `db.sqlite`) or a declared name, then
  `attach=a,b` (`main` attaches `db.sqlite` as schema `store`), `mode=ro`,
  `_pragma=name(value)`, `_txlock=immediate` and `pageRows=N`.
- Values scan as `int64`, `float64`, `string`, `[]byte`, `time.Time` or
  `nil`; BLOBs (for example float32 vectors) round-trip exactly.
- Large queries stream in cursor pages (1000 rows by default) with no row
  limit; close `Rows` early to free the cursor.
- Transactions are `BEGIN`/`COMMIT`/`ROLLBACK` on one connection;
  `sql.TxOptions{ReadOnly: true}` refuses writes.
- `ATTACH`, `DETACH` and `VACUUM INTO` are refused from SQL. Import an
  existing file with `dynapp-shell-agent hosted import-db <storeId> <name> <file>`
  while the server is stopped.
- Native tests: wire `wasmserver.TestHost` to a fake (or, in the agent's
  own tests, to a real host).

### SQL functions (`db.functions`, service mode)

```go
func init() {
	sqldriver.RegisterFunction("unpack_text", 1, true, func(args []driver.Value) (driver.Value, error) {
		data, _ := args[0].([]byte)
		return decode(data)
	})
}
```

Every connection the driver opens declares the registered functions, so
SQL that calls them works in SELECT lists, WHERE clauses, UPSERTs, triggers
and (when deterministic) indexes. The agent calls the function back
while the statement runs. Arguments arrive as `int64`, `float64`,
`string`, `[]byte` or `nil`, and an error fails the statement. Rules:
- Call it from `init`.
- The server must run in service mode (import `wasmserver/service`,
  declare `"service": true`, and require `db.functions`).
- Names are lowercase, at least 3 characters, at most 32 functions, and
  never a built-in SQLite name.
- The function must not use the database.

Each call is a host-to-guest round trip in binary frames, about 12 µs on an
Apple M1 Pro, plus about 6 µs per KB of arguments and result.
See [docs/contract-db-functions.md](../docs/contract-db-functions.md).

`wasmserver.CallRaw(op, argsJSON)` returns an op's raw JSON result for code
that decodes large results itself. The host protocol is in
[docs/contract-db-v2.md](../docs/contract-db-v2.md).

## Public HTTP, media folders and streamed bodies (agent 0.1.138+)

See section 4c of the hosted contract for the manifest (`server.http`,
`server.assets`, `server.files`, `server.media`) and limits.

- `ctx.Public` is true on the public listener; `ctx.User` is nil there
  unless the client sent a DynApp token. `req.QueryAll`, `req.RemoteAddr`,
  `req.Scheme` and `req.Host` are set, and `authorization`/`cookie` headers
  pass through so the server can authenticate its own clients.
- `FS.Roots/List/Stat/Read` read the owner's folders (`server.files`);
  with agent capability `fs.wasi` the folders are also mounted read-only
  (below).
- `Media.Probe/ExtractImage/ExtractSubtitle/StopTranscode` run host
  ffprobe/ffmpeg (`server.media`); code `Unavailable` without them.
- `Image.Info/Resize` decode and scale on the host.
- Return `&wasmserver.Response{File: &wasmserver.FileBody{Path: p}}` (or
  `Blob`, `Asset`, `Transcode`) and the agent streams the body with Range.
  `Transcode` takes typed fields only; the agent builds the ffmpeg command.
- Set `Server.WebSocket` for paths in `server.websocket` or
  `server.http.websocket`; reply
  `&WSReply{Accept: true}` to an `open` event, and call `WS.Send/Close/List`
  from any call.

[testdata/mediaguest](testdata/mediaguest/main.go) uses these helpers; the
agent's tests build and run it.

## Folder mounts and file watching (agent capabilities `fs.wasi`, `fs.watch`)

See [docs/contract-fs-wasi-watch.md](../docs/contract-fs-wasi-watch.md).

- With `server.files`, each owner folder is mounted read-only in the
  module's file system at `Root.GuestPath` (equal to `Root.Path` on macOS
  and Linux; `C:\Photos` → `/c/Photos` on Windows). Use `os.Open`,
  `os.ReadFile`, `os.ReadDir` and `filepath.WalkDir` directly; writes fail
  with "read-only file system". `FS.GuestPath(hostPath)` converts a host
  path from `FS.List` or a watch batch. This is much faster than
  `FS.Read`/`FS.List` (agent benchmark on an M1 Pro: a 20 MB
  `os.ReadFile` in ~0.13 s vs ~18 s through 1 MiB `FS.Read` calls; a
  5000-entry `os.ReadDir` in ~50 ms vs ~1 s for `FS.List`).
- Add `"watch": true` to `server.files` to get changes:
  `Server.OnFsChange(ctx *FsChangeContext)` receives each coalesced batch
  (`Changes []WatchChange{Path, Op}`, `Overflow []string` roots to rescan)
  in call mode. A service-mode server ranges over `FS.Watch(ctx)` instead.

[testdata/fsguest](testdata/fsguest/main.go) uses the mounts; the agent's
tests and benchmarks build and run it.

## Writable folders (agent capabilities `disk.v1`, `fs.write`)

See [docs/contract-fs-write.md](../docs/contract-fs-write.md).

- `server.disk` (`quotaMB`, default 1024) gives the server a private
  read-write folder mounted at `wasmserver.DiskPath` (`/data`). Use `os`
  and `path/filepath` as usual: create, write, append, truncate, rename,
  remove, `MkdirAll`, `Chtimes`. Past the quota a write fails with
  `syscall.ENOSPC` ("no space left on device"). `Disk.Usage()` returns
  bytes used (file sizes plus 512 bytes per file and folder) and the
  quota. The folder is not in backups.
- `server.files` with `"write": true` mounts the owner's folders
  read-write at `Root.GuestPath` (no quota). Without it they stay
  read-only (EROFS). `FS.*` host calls stay read-only either way.
- `FS.Link(from, to)`, `FS.Rename(from, to)` (capability `fs.links`) and
  `FS.Space(path)` (capability `fs.space`) do what `os` cannot in the
  sandbox: hard links, moves between two owner folders on one drive, and
  free space. Copy the file when `Link` or `Rename` fails with code
  `CrossDevice` or `Unsupported`.
- Otherwise symlinks and hard links cannot be created; `os.Chmod` succeeds and
  changes nothing.
- `ServeGuestFile(w, r, "/data/thumbs/x.jpg")` (or
  `Response.File = &FileBody{GuestPath: ...}`) lets the host stream a
  file from any mount with Range support. `GuestPath` wins over `Path`.
  `ServeGuestFileChecked(w, r, guestPath, openFile)` also sends the open
  file's size and modification time; the host answers 503 (retry) rather
  than stream a file replaced since the handler checked it.

Writing 2000 files of 50 KB through `/data` takes about 0.45–0.6 s on an
M1 Pro (native Go: about 0.15 s).

## Real-time servers: ticks, binary WebSockets, memory

See section 4d of the hosted contract. Declare what you use in
`server.requires` (`server.tick`, `ws.binary`).

- `"tick": {"hz": 30}` (1–60) calls `Server.Tick` with a `TickContext`
  (`StoreID`, `Now`, `DtMs`, `Tick`) that often, serialized with other
  calls. Late ticks are dropped, so step by `DtMs`. Return `pause` true to
  stop ticking until the next request or WebSocket event; without `Tick`
  the first tick pauses.
- `WSEvent.Binary` holds a binary frame's payload (nil for text). Reply
  with `WSReply.SendBinary`, or call `WS.SendBinary(connID, data)`.
  `WS.SendMany(connIDs, text)` and `WS.SendManyBinary(connIDs, data)` send
  one frame to many connections in one host call and return the ids that
  could not take it.
- `"memoryMB": 512` (128–1024, default 128) raises the module's memory
  limit; entries may be up to 64 MiB.

## Service mode: one long-running, concurrent instance

Declare `"service": true` (with `"runtime": "wasm"` and
`"requires": ["wasm.service"]`) and add a blank import:

```go
import (
	"github.com/amitbet/dynapp-agent/wasmserver"
	_ "github.com/amitbet/dynapp-agent/wasmserver/service"
)
```

The agent then starts the module once and keeps it running. Requests,
hooks, ticks, WebSocket events and assistant calls are delivered as events,
each handled in its own goroutine, and every host call (`DB`, `Net`,
`Blobs`, `Call`, …) parks only its own goroutine while the host works, so
slow calls overlap (up to 32 run on the host at once).

- **Handlers run concurrently and must be goroutine-safe.** Guard shared
  package-level state with `sync.Mutex`, `sync/atomic` or channels.
- **Goroutines, tickers and timers keep running between requests**, for the
  life of the runtime. Start background loops in `OnStart`: it runs again
  when the runtime restarts. An unrecovered panic in a background goroutine
  crashes the runtime (a panic inside a handler still becomes a `Panic`
  error reply).
- The 10 s budget caps computation between host calls or idle periods, not
  a whole request; each event must be answered within 3 minutes, and a
  missed deadline fails only that event.
- Statements on the default `DB` connection run one at a time; do not run
  `BEGIN`…`COMMIT` on it from concurrent handlers.
- `Server.ParallelGET` is ignored in service mode.
- Host calls from `init` are synchronous; the asynchronous mode starts when
  the agent calls the serve loop.

Without `"service": true` the same module runs in the default per-call
mode. Native tests (`TestHost`, `Dispatch`) are unchanged. See
[testdata/serviceguest](testdata/serviceguest/main.go) and
[docs/contract-service-mode.md](../docs/contract-service-mode.md).

## `net/http` adapter

Contract: [docs/contract-net-http.md](../docs/contract-net-http.md).

```go
mux := http.NewServeMux()
mux.HandleFunc("GET /api/photos/{id}", func(w http.ResponseWriter, r *http.Request) {
	user := wasmserver.ContextFrom(r).User
	_ = user
	wasmserver.ServeBlob(w, r, "photo-"+r.PathValue("id"), "image/jpeg")
})
mux.HandleFunc("GET /api/predict", func(w http.ResponseWriter, r *http.Request) {
	client := &http.Client{Transport: wasmserver.HTTPTransport, Timeout: 20 * time.Second}
	res, err := client.Get(serviceURL + "/predict?q=" + url.QueryEscape(r.URL.Query().Get("q")))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	io.Copy(w, res.Body)
})

func init() { wasmserver.Serve(&wasmserver.Server{Handle: wasmserver.HTTPHandler(mux)}) }
```

- `HTTPHandler(h)` runs an ordinary `http.Handler` as `Server.Handle`.
  The request has method, path, query (repeated values from `QueryAll`),
  headers, body, `RemoteAddr`, `Host` and scheme (`r.TLS` set for https);
  `ContextFrom(r)` returns the `*Context`. The response is buffered:
  default status 200, text bodies as `Body`, binary as `BodyBase64`,
  repeated headers (several `Set-Cookie`) once per value through
  `Response.HeaderValues`. `Flush` is a no-op.
- `ServeFile(w, r, hostPath)` and `ServeBlob(w, r, key, contentType)` turn
  the response into `Response.File` / `Response.Blob`, which the host
  streams with Range and conditional requests. Outside the adapter,
  `ServeFile` falls back to `http.ServeFile` and `ServeBlob` answers 500
  with `ErrBlobNeedsHost`.
- `HTTPTransportManual` (capability `net.redirects`) leaves redirects to
  `http.Client`, so cookie jars, `CheckRedirect` and redirects to other
  schemes work as in native Go. Repeated headers keep their separate values.
- `HTTPTransport` is an `http.RoundTripper` over `net.request`: the URL
  must match `server.net` (`connect` or an owner-configured origin, see
  `configKeys`); the context deadline becomes `timeoutMs` (≤ 60 s); the host
  follows redirects; bodies are limited to 16 MiB.
