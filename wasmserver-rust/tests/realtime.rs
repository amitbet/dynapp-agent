use dynapp_wasmserver::serde_json::{json, Value};
use dynapp_wasmserver::{dispatch_with, host, Context, Error, Request, Response, Server, TickContext, WsEvent, WsReply};
use std::cell::RefCell;
use std::rc::Rc;

/// Pauses on even ticks and echoes binary frames.
struct Game {
    ticks: Vec<TickContext>,
}

impl Server for Game {
    fn handle(&mut self, _req: Request, _ctx: Context) -> Result<Response, Error> {
        Ok(Response::json(200, &json!({ "ticks": self.ticks.len() })))
    }

    fn on_tick(&mut self, ctx: TickContext) -> Result<bool, Error> {
        let pause = ctx.tick % 2 == 0;
        self.ticks.push(ctx);
        Ok(pause)
    }

    fn websocket_enabled(&self) -> bool {
        true
    }

    fn websocket(&mut self, event: WsEvent) -> Result<Option<WsReply>, Error> {
        match event.binary {
            Some(data) => {
                host::ws::send_binary(&event.conn_id, &data)?;
                Ok(Some(WsReply { send: vec![format!("{} bytes", data.len())], send_binary: vec![data], ..Default::default() }))
            }
            None => Ok(None),
        }
    }
}

fn run(input: Value) -> Value {
    let reply = dispatch_with(|| Box::new(Game { ticks: vec![] }), &serde_json::to_vec(&input).unwrap());
    serde_json::from_slice(&reply).unwrap()
}

#[test]
fn ticks_and_binary_frames() {
    let calls = Rc::new(RefCell::new(Vec::<String>::new()));
    let log = calls.clone();
    host::set_test_host(move |op, args| {
        log.borrow_mut().push(format!("{op} {}", String::from_utf8_lossy(args)));
        match op {
            "ws.sendMany" => br#"{"result":["c2"]}"#.to_vec(),
            _ => br#"{"result":null}"#.to_vec(),
        }
    });
    let ctx = json!({"storeId":"acme/game","now":1000,"dtMs":50,"tick":1});
    assert_eq!(run(json!({"kind":"hook","input":{"name":"onTick","ctx":ctx}})), json!({"ok":true,"result":null}));
    let paused = run(json!({"kind":"hook","input":{"name":"onTick","ctx":{"storeId":"acme/game","now":1050,"dtMs":50,"tick":2}}}));
    assert_eq!(paused, json!({"ok":true,"result":{"pause":true}}));
    assert_eq!(run(json!({"kind":"handle","input":{"req":{"path":"/"}}}))["result"]["json"], json!({"ticks":2}));

    let echo = run(json!({"kind":"ws","input":{"event":"message","connId":"c1","binary":"AAEC/w=="}}));
    assert_eq!(echo["result"], json!({"accept":false,"send":["4 bytes"],"sendBinary":["AAEC/w=="]}));
    // Text frames carry no binary payload; the default reply is unchanged.
    assert_eq!(run(json!({"kind":"ws","input":{"event":"open","connId":"c1"}}))["result"], json!({"accept":true}));
    assert_eq!(run(json!({"kind":"ws","input":{"event":"message","connId":"c1","text":"hi"}}))["result"], json!({"accept":false}));
    let bad = run(json!({"kind":"ws","input":{"event":"message","connId":"c1","binary":"%%"}}));
    assert_eq!(bad["error"]["code"], json!("Internal"));

    assert_eq!(host::ws::send_many(&["c1", "c2"], Some("all"), None).unwrap(), vec!["c2".to_string()]);
    host::ws::send_many(&["c1"], None, Some(&[0xde, 0xad])).unwrap();
    assert_eq!(
        calls.borrow().as_slice(),
        [
            r#"ws.send {"bytes":"AAEC/w==","connId":"c1"}"#,
            r#"ws.sendMany {"connIds":["c1","c2"],"text":"all"}"#,
            r#"ws.sendMany {"bytes":"3q0=","connIds":["c1"]}"#,
        ]
    );
}

struct Quiet;

impl Server for Quiet {
    fn handle(&mut self, _req: Request, _ctx: Context) -> Result<Response, Error> {
        Ok(Response::json(200, &json!({})))
    }
}

#[test]
fn default_on_tick_pauses() {
    let reply = dispatch_with(|| Box::new(Quiet), br#"{"kind":"hook","input":{"name":"onTick","ctx":{"tick":1}}}"#);
    assert_eq!(serde_json::from_slice::<Value>(&reply).unwrap(), json!({"ok":true,"result":{"pause":true}}));
}
