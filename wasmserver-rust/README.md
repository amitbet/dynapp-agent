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

## Real-time servers: ticks, binary WebSockets, memory

See section 4d of the hosted contract. Declare what you use in
`server.requires` (`server.tick`, `ws.binary`).

- `"tick": {"hz": 30}` (1–60) calls `Server::on_tick` with a `TickContext`
  (`store_id`, `now`, `dt_ms`, `tick`) that often, serialized with other
  calls. Late ticks are dropped, so step by `dt_ms`. Return `Ok(true)` to
  pause until the next request or WebSocket event; the default
  implementation pauses, so override it to keep ticking.
- `WsEvent.binary` is `Some(bytes)` for a binary frame. Reply with
  `WsReply { send_binary: vec![..], ..Default::default() }`, or call
  `host::ws::send_binary(conn_id, &bytes)`. `host::ws::send_many(&ids,
  Some(text), None)` (or `None, Some(bytes)`) sends one frame to many
  connections in one host call and returns the ids that could not take it.
- `"memoryMB": 512` (128–1024, default 128) raises the module's memory
  limit; entries may be up to 64 MiB.
- C/C++ dependencies built with wasi-sdk `-fwasm-exceptions -mllvm
  -wasm-use-legacy-eh=false` may throw and catch inside the module.

### Modules with C or C++ code

A Rust `cdylib` for `wasm32-wasip1` has no `_initialize`, so wasm-ld wraps
every export in calls to the global constructors and destructors. Pure Rust
doesn't notice, but C++ statics are rebuilt on every agent call (a static
registry that links itself into a list loops forever on the second call).
Link the module as a real reactor, with the EH-enabled C++ runtime and,
when C code calls `clock()`, the process-clock emulation:

```sh
SDK=/path/to/wasi-sdk SYS=$SDK/share/wasi-sysroot
export CC_wasm32_wasip1=$SDK/bin/clang CXX_wasm32_wasip1=$SDK/bin/clang++ AR_wasm32_wasip1=$SDK/bin/llvm-ar
export CFLAGS_wasm32_wasip1="--sysroot=$SYS -fwasm-exceptions -mllvm -wasm-use-legacy-eh=false -D_WASI_EMULATED_PROCESS_CLOCKS"
export CXXFLAGS_wasm32_wasip1="$CFLAGS_wasm32_wasip1 -fexceptions" CXXSTDLIB_wasm32_wasip1=c++
export CARGO_TARGET_WASM32_WASIP1_RUSTFLAGS="-L $SYS/lib/wasm32-wasip1/eh -L $SYS/lib/wasm32-wasip1 \
  -C target-feature=+exception-handling -C link-arg=-lc++abi -C link-arg=-lunwind \
  -C link-arg=-lwasi-emulated-process-clocks \
  -C link-arg=$SYS/lib/wasm32-wasip1/crt1-reactor.o -C link-arg=--export=_initialize"
```

The module then exports `_initialize`, which the agent runs once per
instance. Rayon users: there are no threads, so build the global pool with
`ThreadPoolBuilder::new().num_threads(1).use_current_thread()` before
anything uses it.
