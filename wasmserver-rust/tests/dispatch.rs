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

struct Media;

thread_local! {
    static OPENED_BY: std::cell::RefCell<Option<String>> = std::cell::RefCell::new(None);
}

fn opened_by() -> Option<String> {
    OPENED_BY.with(|cell| cell.borrow().clone())
}

impl Server for Media {
    fn handle(&mut self, req: Request, ctx: Context) -> Result<Response, Error> {
        match req.path.as_str() {
            "/file" => {
                let roots = host::fs::roots()?;
                let entries = host::fs::list(&roots[0].path)?;
                Ok(Response::file(entries[0].path.clone()))
            }
            "/hls" => Ok(Response::transcode(dynapp_wasmserver::TranscodeBody {
                job_id: "j".into(),
                path: "/m/a.mkv".into(),
                output: "hls".into(),
                video_codec: "h264".into(),
                audio_codec: "aac".into(),
                segment_index: 3,
                ..Default::default()
            })),
            _ => Ok(Response::json(200, &json!({ "public": ctx.public, "all": req.query_all, "scheme": req.scheme }))),
        }
    }

    fn websocket_enabled(&self) -> bool {
        true
    }

    fn websocket(&mut self, event: dynapp_wasmserver::WsEvent) -> Result<Option<dynapp_wasmserver::WsReply>, Error> {
        if event.event == "open" {
            let user = event.ctx.as_ref().filter(|ctx| ctx.public).and_then(|ctx| ctx.user.as_ref()).map(|user| user.sub.clone());
            OPENED_BY.with(|cell| *cell.borrow_mut() = user);
        }
        if event.event == "message" {
            host::ws::send(&event.conn_id, &format!("echo:{}", event.text))?;
        }
        Ok(None)
    }
}

#[test]
fn media_helpers_and_websockets() {
    use std::cell::RefCell;
    use std::rc::Rc;
    let sent = Rc::new(RefCell::new(Vec::<String>::new()));
    let log = sent.clone();
    host::set_test_host(move |op, args| {
        let args: Value = serde_json::from_slice(args).unwrap();
        match op {
            "fs.roots" => br#"{"result":[{"path":"/m","name":"m"}]}"#.to_vec(),
            "fs.list" => br#"{"result":{"entries":[{"name":"a.mkv","path":"/m/a.mkv","isDir":false,"size":3,"mtimeMs":1,"ctimeMs":1}]}}"#.to_vec(),
            "ws.send" => {
                log.borrow_mut().push(format!("{}:{}", args["connId"].as_str().unwrap(), args["text"].as_str().unwrap()));
                br#"{"result":null}"#.to_vec()
            }
            "image.resize" => br#"{"result":{"base64":"AAE=","width":2,"height":1,"mime":"image/jpeg"}}"#.to_vec(),
            _ => br#"{"error":{"code":"PermissionDenied","message":"no"}}"#.to_vec(),
        }
    });
    let run = |input: Value| -> Value {
        let reply = dispatch_with(|| Box::new(Media), &serde_json::to_vec(&input).unwrap());
        serde_json::from_slice(&reply).unwrap()
    };
    assert_eq!(run(json!({"kind":"check","input":{}}))["result"]["websocket"], json!(true));
    let file = run(json!({"kind":"handle","input":{"req":{"path":"/file"},"ctx":{"public":true}}}));
    assert_eq!(file["result"], json!({"file":{"path":"/m/a.mkv"}}));
    let hls = run(json!({"kind":"handle","input":{"req":{"path":"/hls"}}}));
    assert_eq!(hls["result"]["transcode"], json!({"jobId":"j","path":"/m/a.mkv","output":"hls","videoCodec":"h264","audioCodec":"aac","segmentIndex":3}));
    let echo = run(json!({"kind":"handle","input":{"req":{"path":"/x","queryAll":{"a":["1","2"]},"scheme":"http"},"ctx":{"user":null,"public":true}}}));
    assert_eq!(echo["result"]["json"], json!({"public":true,"all":{"a":["1","2"]},"scheme":"http"}));
    assert_eq!(run(json!({"kind":"ws","input":{"event":"open","connId":"c1","req":{"path":"/socket"},"ctx":{"user":{"sub":"u9"},"public":true}}}))["result"], json!({"accept":true}));
    assert_eq!(opened_by().as_deref(), Some("u9"));
    run(json!({"kind":"ws","input":{"event":"message","connId":"c1","text":"hi"}}));
    assert_eq!(sent.borrow().as_slice(), ["c1:echo:hi"]);
    let resized = host::image::resize(&host::image::Source { blob: "k".into(), ..Default::default() }, 2, 0, 80, "jpeg").unwrap();
    assert_eq!((resized.data, resized.width, resized.mime.as_str()), (vec![0, 1], 2, "image/jpeg"));
    assert_eq!(host::media::probe("/m/a.mkv").unwrap_err().code(), "PermissionDenied");
}
