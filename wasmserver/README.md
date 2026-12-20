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

## Public HTTP, media folders and streamed bodies (agent 0.1.138+)

See section 4c of the hosted contract for the manifest (`server.http`,
`server.assets`, `server.files`, `server.media`) and limits.

- `ctx.Public` is true on the public listener; `ctx.User` is nil there
  unless the client sent a DynApp token. `req.QueryAll`, `req.RemoteAddr`,
  `req.Scheme` and `req.Host` are set, and `authorization`/`cookie` headers
  pass through so the server can authenticate its own clients.
- `FS.Roots/List/Stat/Read` read the owner's folders (`server.files`).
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
- `HTTPTransport` is an `http.RoundTripper` over `net.request`: the URL
  must match `server.net` (`connect` or an owner-configured origin, see
  `configKeys`); the context deadline becomes `timeoutMs` (≤ 60 s); the host
  follows redirects; bodies are limited to 16 MiB.
