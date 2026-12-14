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
