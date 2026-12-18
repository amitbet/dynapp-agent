# dynapp-wasmserver

Write hosted DynApp servers in Rust. The agent installs the package from
Dyner and runs the module in its Wasm sandbox (see "Wasm servers" in
[docs/hosted-servers.md](../docs/hosted-servers.md)).

```toml
[lib]
crate-type = ["cdylib"]

[dependencies]
dynapp-wasmserver = { git = "https://github.com/amitbet/dynapp-agent" }
```

```rust
use dynapp_wasmserver::serde_json::json;
use dynapp_wasmserver::{export_server, host, Context, Error, Request, Response, Server};

#[derive(Default)]
struct Notes;

impl Server for Notes {
    fn handle(&mut self, _req: Request, ctx: Context) -> Result<Response, Error> {
        let rows = host::db::query("SELECT text FROM notes WHERE owner = ?", &[json!(ctx.sub())])?;
        Ok(Response::json(200, &json!({ "notes": rows })))
    }
}

export_server!(Notes::default());
```

```sh
rustup target add wasm32-wasip1
cargo build --release --target wasm32-wasip1
cp target/wasm32-wasip1/release/<crate>.wasm content/server.wasm
```

```json
"server": { "runtime": "wasm", "entry": "server.wasm", "provides": [{ "api": "you/notes", "v": 1 }], "permissions": [ … ] }
```

- Implement `Server::handle`; `on_install`, `on_start`, `assistant` and
  `call_tool` (MCP tools, needs `server.agent`) are optional.
- Host APIs live in `host`: `db`, `blobs`, `secrets`, `net`, `config`,
  `log`, `uuid`, and `call(op, &args)` for the rest (`crypto.*`). A missing
  permission fails with code `PermissionDenied`.
- A panic aborts the instance and the agent restarts it; return `Error`
  instead. The server value lives until the runtime restarts.

Unit-test natively with `host::set_test_host` and `dispatch_with`.
[examples/items.rs](examples/items.rs) is a complete server that the
agent's tests build and run.

## Public HTTP, media folders and streamed bodies (agent 0.1.138+)

See section 4c of the hosted contract for the manifest and limits.
`Context.public`, `Request.query_all`, `remote_addr`, `scheme` and `host`
describe public requests (`ctx.user` is `None` without a DynApp token).
`host::fs`, `host::media`, `host::image` and `host::ws` wrap the host ops.
Return `Response::file(path)`, `Response::blob(key)`,
`Response::asset(archive, path)` or `Response::transcode(TranscodeBody {..})`
to let the agent stream the body. Implement `Server::websocket` and return
`true` from `websocket_enabled` to handle WebSocket events.
