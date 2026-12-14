use dynapp_wasmserver::serde_json::{json, Value};
use dynapp_wasmserver::{dispatch_with, host, Context, Error, Request, Response, Server};

struct Echo;

impl Server for Echo {
    fn handle(&mut self, req: Request, ctx: Context) -> Result<Response, Error> {
        if req.path == "/fail" {
            return Err(Error::coded("Nope", "failed"));
        }
        let id = host::uuid()?;
        Ok(Response::json(200, &json!({ "path": req.path, "user": ctx.sub(), "id": id, "body": req.bytes()? })))
    }
}

fn call(input: Value) -> Value {
    let reply = dispatch_with(|| Box::new(Echo), &serde_json::to_vec(&input).unwrap());
    serde_json::from_slice(&reply).unwrap()
}

#[test]
fn dispatches_like_the_agent() {
    host::set_test_host(|op, _args| match op {
        "uuid" => br#"{"result":"id-1"}"#.to_vec(),
        _ => br#"{"error":{"code":"PermissionDenied","message":"no"}}"#.to_vec(),
    });
    assert_eq!(call(json!({"kind":"check","input":{}})), json!({"ok":true,"result":{"handle":true,"assistant":false}}));
    let reply = call(json!({"kind":"handle","input":{"req":{"path":"/x","bodyBase64":"AAH/"},"ctx":{"user":{"sub":"u1"}}}}));
    assert_eq!(reply["result"]["json"], json!({"path":"/x","user":"u1","id":"id-1","body":[0,1,255]}));
    assert_eq!(reply["result"]["status"], json!(200));
    let failed = call(json!({"kind":"handle","input":{"req":{"path":"/fail"}}}));
    assert_eq!(failed, json!({"ok":false,"error":{"code":"Nope","message":"failed"}}));
    let tool = call(json!({"kind":"tool","input":{"name":"x"}}));
    assert_eq!(tool["error"]["code"], json!("UnknownTool"));
    assert_eq!(host::db::exec("x", &[]).unwrap_err().code(), "PermissionDenied");
}
