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
- Host APIs: `DB`, `Blobs`, `Secrets`, `Net`, `Config`, `Log`, `UUID`, and
  `Call(op, args, &result)` for the rest (`crypto.*`, `randomBase64`). Each
  needs its `server.permissions` entry; a missing one fails with
  `*Error{Code: "PermissionDenied"}`.
- Return `*wasmserver.Error` to report a code. A panic becomes a `Panic`
  error and does not restart the runtime; a call over its 10 s budget does.
- Package-level state survives between calls until the runtime restarts.
  Calls are serialized; don't start goroutines that must outlive a call.
  `net/http` and the filesystem are not available: use `Net` and `DB`/`Blobs`.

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
