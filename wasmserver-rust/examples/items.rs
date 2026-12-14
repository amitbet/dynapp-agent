//! A small hosted DynApp server in Rust. The agent's tests build it to Wasm
//! and run it; it doubles as a starting point.
//!
//! cargo build --release --target wasm32-wasip1 --example items

use dynapp_wasmserver::serde_json::{json, Value};
use dynapp_wasmserver::{export_server, host, Assistant, Context, Error, HookContext, Request, Response, Server, ToolInfo};

#[derive(Default)]
struct Items {
    // Lives until the runtime restarts.
    calls: u64,
}

impl Server for Items {
    fn on_start(&mut self, ctx: HookContext) -> Result<(), Error> {
        match host::db::exec("CREATE TABLE IF NOT EXISTS items (id TEXT PRIMARY KEY, owner TEXT, text TEXT)", &[]) {
            Err(e) if e.code() != "PermissionDenied" => return Err(e),
            _ => {}
        }
        host::log("info", &format!("example started for {}", ctx.store_id));
        Ok(())
    }

    fn handle(&mut self, req: Request, ctx: Context) -> Result<Response, Error> {
        self.calls += 1;
        match (req.method.as_str(), req.path.as_str()) {
            (_, "/v1/hello") => Ok(Response::json(200, &json!({ "hello": ctx.sub(), "calls": self.calls, "query": req.query.get("q") }))),
            ("POST", "/v1/items") => {
                #[derive(serde::Deserialize)]
                struct Body {
                    text: String,
                }
                let body: Body = match req.json() {
                    Ok(body) => body,
                    Err(e) => return Ok(Response::json(400, &json!({ "error": e.to_string() }))),
                };
                let id = host::uuid()?;
                host::db::exec("INSERT INTO items (id, owner, text) VALUES (?, ?, ?)", &[json!(id), json!(ctx.sub()), json!(body.text)])?;
                Ok(Response::json(201, &json!({ "id": id })))
            }
            (_, "/v1/items") => {
                let items = host::db::query("SELECT id, text FROM items WHERE owner = ? ORDER BY text", &[json!(ctx.sub())])?;
                Ok(Response::json(200, &json!({ "items": items })))
            }
            (_, "/v1/print") => {
                println!("printed to stdout");
                Ok(Response::text(200, "ok"))
            }
            (_, "/v1/fail") => Err(Error::coded("Teapot", "deliberate failure")),
            (_, "/v1/spin") => loop {
                self.calls = std::hint::black_box(self.calls.wrapping_add(1));
            },
            _ => Ok(Response::json(404, &json!({ "error": "no route" }))),
        }
    }

    fn assistant(&self) -> Option<Assistant> {
        Some(Assistant {
            name: "example".into(),
            instructions: "You answer questions about the user's items.".into(),
            tools: vec![ToolInfo { name: "count_items".into(), description: "Count the user's items".into(), input_schema: json!({ "type": "object" }) }],
        })
    }

    fn call_tool(&mut self, name: &str, _args: Value, ctx: Context) -> Result<Value, Error> {
        match name {
            "count_items" => {
                let rows = host::db::query("SELECT count(*) AS n FROM items WHERE owner = ?", &[json!(ctx.sub())])?;
                Ok(json!({ "count": rows[0]["n"], "user": ctx.sub() }))
            }
            _ => Err(Error::coded("UnknownTool", format!("unknown tool {name}"))),
        }
    }
}

export_server!(Items::default());
