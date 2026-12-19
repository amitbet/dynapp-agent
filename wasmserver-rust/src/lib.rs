//! Write hosted DynApp servers in Rust.
//!
//! Build a WASI preview 1 reactor (`crate-type = ["cdylib"]`) and ship the
//! `.wasm` file as the package's `server.entry` with `"runtime": "wasm"`:
//!
//! ```sh
//! cargo build --release --target wasm32-wasip1
//! ```
//!
//! ```ignore
//! use dynapp_wasmserver::{export_server, Context, Error, Request, Response, Server};
//!
//! #[derive(Default)]
//! struct Hello;
//!
//! impl Server for Hello {
//!     fn handle(&mut self, req: Request, ctx: Context) -> Result<Response, Error> {
//!         Ok(Response::json(200, &serde_json::json!({ "path": req.path, "user": ctx.sub() })))
//!     }
//! }
//!
//! export_server!(Hello::default());
//! ```
//!
//! The DynApp agent runs the module with wazero, 128 MB of memory (app.json
//! `server.memoryMB` raises it to 1024) and a 10-second budget per call. Calls are serialized and the server value lives
//! until the runtime restarts. A panic aborts the instance (Wasm has no
//! unwinding); the agent restarts it, so return [`Error`] instead. Host APIs
//! in [`host`] need the matching `server.permissions` entry in app.json.

use serde::{de::DeserializeOwned, Deserialize, Serialize};
use serde_json::{json, Value};
use std::cell::RefCell;
use std::collections::HashMap;
use std::fmt;

pub mod base64;
pub mod host;
mod transport;

pub use serde_json;

/// The HTTP request the agent passes to [`Server::handle`]. Binary bodies
/// arrive in `body_base64`.
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Request {
    pub method: String,
    pub path: String,
    pub query: HashMap<String, String>,
    pub headers: HashMap<String, String>,
    pub body: Option<String>,
    pub body_base64: Option<String>,
    /// Every value of repeated query keys (public HTTP servers only).
    pub query_all: HashMap<String, Vec<String>>,
    /// The client's address (public HTTP servers only).
    pub remote_addr: String,
    /// How the client reached the server, for absolute URLs (public only).
    pub scheme: String,
    pub host: String,
}

impl Request {
    /// The request body, decoding `body_base64` when needed.
    pub fn bytes(&self) -> Result<Vec<u8>, Error> {
        if let Some(encoded) = &self.body_base64 {
            return base64::decode(encoded).ok_or_else(|| Error::coded("BadRequest", "the body is not base64"));
        }
        Ok(self.body.clone().unwrap_or_default().into_bytes())
    }

    /// Decodes the JSON body.
    pub fn json<T: DeserializeOwned>(&self) -> Result<T, Error> {
        let data = self.bytes()?;
        if data.is_empty() {
            return Err(Error::coded("BadRequest", "the request has no body"));
        }
        serde_json::from_slice(&data).map_err(|e| Error::coded("BadRequest", format!("the request body is not valid JSON: {e}")))
    }
}

/// The signed-in user a request or tool call belongs to.
#[derive(Debug, Clone, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct User {
    pub sub: String,
    pub email: String,
    pub name: String,
    pub role: String,
    /// Last fresh Google sign-in in ms since the epoch (step-up sign-in).
    pub auth_time: Option<i64>,
    pub amr: Vec<String>,
}

/// Accompanies a request or tool call.
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Context {
    pub turn: Option<Value>,
    /// `None` on a public request without a DynApp token.
    pub user: Option<User>,
    pub api: String,
    pub request_id: String,
    /// True for requests on the public listener (`server.http`).
    pub public: bool,
}

impl Context {
    /// The user's subject, or "" without a user.
    pub fn sub(&self) -> &str {
        self.user.as_ref().map(|u| u.sub.as_str()).unwrap_or("")
    }
}

/// Accompanies [`Server::on_tick`] (app.json `server.tick`).
#[derive(Debug, Clone, Default, PartialEq, Eq, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct TickContext {
    pub store_id: String,
    /// The tick's time in ms since the epoch.
    pub now: i64,
    /// Time since the previous tick in ms.
    pub dt_ms: i64,
    /// Counts ticks from 1 since the server started.
    pub tick: i64,
}

/// Accompanies `on_install` and `on_start`. It has no user.
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct HookContext {
    pub now: i64,
    pub store_id: String,
}

/// What [`Server::handle`] returns. Set one of `json`, `body` or
/// `body_base64`; the agent picks a Content-Type when `headers` has none.
#[derive(Debug, Clone, Default, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Response {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub submit: Option<Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub status: Option<u16>,
    #[serde(skip_serializing_if = "HashMap::is_empty")]
    pub headers: HashMap<String, String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub json: Option<Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub body: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub body_base64: Option<String>,
    /// Host-streamed bodies: set at most one, and none of json/body.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub file: Option<FileBody>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub blob: Option<BlobBody>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub asset: Option<AssetBody>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub transcode: Option<TranscodeBody>,
}

/// Streams a file under a `server.files` root (Range, HEAD, ETag).
#[derive(Debug, Clone, Default, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct FileBody {
    pub path: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub content_type: String,
    /// Sends `Content-Disposition: attachment` with this file name.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub download: String,
}

/// Streams a `server.blobs` object with Range support.
#[derive(Debug, Clone, Default, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct BlobBody {
    pub key: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub content_type: String,
}

/// Streams a file from a `server.assets` archive.
#[derive(Debug, Clone, Default, Serialize)]
pub struct AssetBody {
    pub archive: String,
    pub path: String,
}

/// Runs host ffmpeg (`server.media` with `"transcode": true`). The host
/// builds every ffmpeg argument from these validated fields.
#[derive(Debug, Clone, Default, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct TranscodeBody {
    pub job_id: String,
    pub path: String,
    /// "progressive" or "hls".
    pub output: String,
    /// mp4, mkv, webm, ts, mp3, aac, flac, ogg or opus.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub container: String,
    #[serde(skip_serializing_if = "is_zero_f64")]
    pub start_seconds: f64,
    /// copy, h264, hevc, vp9 or av1; empty = no video.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub video_codec: String,
    /// copy, aac, mp3, opus, flac or ac3; empty = no audio.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub audio_codec: String,
    #[serde(skip_serializing_if = "is_zero_i64")]
    pub video_bitrate: i64,
    #[serde(skip_serializing_if = "is_zero_i64")]
    pub audio_bitrate: i64,
    #[serde(skip_serializing_if = "is_zero_i64")]
    pub audio_channels: i64,
    #[serde(skip_serializing_if = "is_zero_i64")]
    pub max_width: i64,
    #[serde(skip_serializing_if = "is_zero_i64")]
    pub max_height: i64,
    #[serde(skip_serializing_if = "is_zero_f64")]
    pub max_framerate: f64,
    /// Absolute ffprobe stream indexes.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub video_stream: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub audio_stream: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub burn_subtitle: Option<i64>,
    /// HLS only.
    #[serde(skip_serializing_if = "is_zero_f64")]
    pub segment_seconds: f64,
    /// -1 is the fMP4 init segment.
    #[serde(skip_serializing_if = "is_zero_i64")]
    pub segment_index: i64,
    /// "ts" or "mp4".
    #[serde(skip_serializing_if = "String::is_empty")]
    pub segment_format: String,
}

fn is_zero_i64(value: &i64) -> bool { *value == 0 }
fn is_zero_f64(value: &f64) -> bool { *value == 0.0 }

/// One WebSocket event: "open" (`req` is set; accept to keep it),
/// "message" (`text`, or `binary` for a binary frame) or "close".
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct WsEvent {
    pub event: String,
    pub conn_id: String,
    pub req: Option<Request>,
    pub text: String,
    /// A binary frame's payload (`None` for text frames).
    #[serde(deserialize_with = "deserialize_base64")]
    pub binary: Option<Vec<u8>>,
    pub ctx: Option<Context>,
}

/// Answers a [`WsEvent`]; `send` (text frames), then `send_binary` (binary
/// frames), go to that connection.
#[derive(Debug, Clone, Default, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct WsReply {
    pub accept: bool,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub send: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty", serialize_with = "serialize_base64_list")]
    pub send_binary: Vec<Vec<u8>>,
}

fn deserialize_base64<'de, D: serde::Deserializer<'de>>(deserializer: D) -> Result<Option<Vec<u8>>, D::Error> {
    match Option::<String>::deserialize(deserializer)? {
        None => Ok(None),
        Some(text) => base64::decode(&text).map(Some).ok_or_else(|| serde::de::Error::custom("binary is not base64")),
    }
}

fn serialize_base64_list<S: serde::Serializer>(frames: &[Vec<u8>], serializer: S) -> Result<S::Ok, S::Error> {
    serializer.collect_seq(frames.iter().map(|frame| base64::encode(frame)))
}

impl Response {
    /// Streams a file under a media root.
    pub fn file(path: impl Into<String>) -> Response {
        Response { file: Some(FileBody { path: path.into(), ..Default::default() }), ..Default::default() }
    }

    /// Streams a blob.
    pub fn blob(key: impl Into<String>) -> Response {
        Response { blob: Some(BlobBody { key: key.into(), ..Default::default() }), ..Default::default() }
    }

    /// Streams a file from an assets archive.
    pub fn asset(archive: impl Into<String>, path: impl Into<String>) -> Response {
        Response { asset: Some(AssetBody { archive: archive.into(), path: path.into() }), ..Default::default() }
    }

    /// Streams a host transcode.
    pub fn transcode(body: TranscodeBody) -> Response {
        Response { transcode: Some(body), ..Default::default() }
    }
}

impl Response {
    /// A JSON response.
    pub fn json<T: Serialize + ?Sized>(status: u16, value: &T) -> Response {
        Response { status: Some(status), json: Some(serde_json::to_value(value).unwrap_or(Value::Null)), ..Default::default() }
    }

    /// A text/plain response.
    pub fn text(status: u16, text: impl Into<String>) -> Response {
        Response { status: Some(status), body: Some(text.into()), ..Default::default() }
    }

    /// A binary response.
    pub fn binary(status: u16, data: &[u8], content_type: &str) -> Response {
        let mut headers = HashMap::new();
        headers.insert("Content-Type".to_string(), content_type.to_string());
        Response { status: Some(status), headers, body_base64: Some(base64::encode(data)), ..Default::default() }
    }
}

/// An error with an optional code. Host API failures carry the host's code
/// (for example `PermissionDenied`).
#[derive(Debug, Clone, Default, Deserialize, Serialize)]
pub struct Error {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub code: Option<String>,
    #[serde(default)]
    pub message: String,
}

impl Error {
    pub fn new(message: impl Into<String>) -> Error {
        Error { code: None, message: message.into() }
    }

    pub fn coded(code: impl Into<String>, message: impl Into<String>) -> Error {
        Error { code: Some(code.into()), message: message.into() }
    }

    /// The error's code, or "".
    pub fn code(&self) -> &str {
        self.code.as_deref().unwrap_or("")
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match &self.code {
            Some(code) => write!(f, "{code}: {}", self.message),
            None => write!(f, "{}", self.message),
        }
    }
}

impl std::error::Error for Error {}

impl From<serde_json::Error> for Error {
    fn from(error: serde_json::Error) -> Error {
        Error::coded("Internal", error.to_string())
    }
}

/// One assistant tool as the coding agent sees it.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ToolInfo {
    pub name: String,
    pub description: String,
    pub input_schema: Value,
}

/// The MCP tools a coding agent may use (requires `server.agent`).
#[derive(Debug, Clone, Serialize)]
pub struct Assistant {
    /// Tools appear as `mcp__<name>__<tool>`.
    pub name: String,
    /// Appended to the agent's system prompt.
    pub instructions: String,
    pub tools: Vec<ToolInfo>,
}

/// A hosted server.
pub trait Server {
    /// Answers every authenticated request.
    fn handle(&mut self, req: Request, ctx: Context) -> Result<Response, Error>;

    fn features(&self) -> Value { json!({}) }
    fn on_job(&mut self, _ctx: HookContext) -> Result<u64, Error> { Ok(0) }
    fn custom_routes(&self) -> bool { false }
    fn structured_completion(&self) -> bool { false }
    fn delete_session(&mut self, _user: User, _session: String) -> Result<(), Error> { Ok(()) }
    fn skills(&self) -> Vec<Value> { vec![] }
    fn complete(&mut self, reply: String, _ctx: Context) -> Result<String, Error> { Ok(reply) }
    fn prepare(&mut self, _ctx: Context) -> Result<Value, Error> { Ok(json!({})) }

    /// Runs once, the first time the installed server starts.
    fn on_install(&mut self, _ctx: HookContext) -> Result<(), Error> {
        Ok(())
    }

    /// Runs each time the runtime starts.
    fn on_start(&mut self, _ctx: HookContext) -> Result<(), Error> {
        Ok(())
    }

    /// Runs at the rate app.json `server.tick` sets. Return `Ok(true)` to
    /// pause ticks until the next request or WebSocket event. The default
    /// pauses, so a server without ticks costs nothing.
    fn on_tick(&mut self, _ctx: TickContext) -> Result<bool, Error> {
        Ok(true)
    }

    /// Whether [`Server::websocket`] is implemented (paths in app.json
    /// `server.websocket` or `server.http.websocket`).
    fn websocket_enabled(&self) -> bool {
        false
    }

    /// Handles WebSocket events. `Ok(None)` accepts an open and does
    /// nothing for other events.
    fn websocket(&mut self, _event: WsEvent) -> Result<Option<WsReply>, Error> {
        Err(Error::coded("NoHandler", "this server does not handle WebSockets"))
    }

    /// The assistant, required when app.json declares `server.agent`.
    fn assistant(&self) -> Option<Assistant> {
        None
    }

    /// Runs assistant tool `name`.
    fn call_tool(&mut self, name: &str, _args: Value, _ctx: Context) -> Result<Value, Error> {
        Err(Error::coded("UnknownTool", format!("unknown tool {name}")))
    }
}

/// Exports `dynapp_call` for the server built by `$make` (evaluated on the
/// first call).
#[macro_export]
macro_rules! export_server {
    ($make:expr) => {
        #[no_mangle]
        pub extern "C" fn dynapp_call() {
            $crate::__dynapp_call(|| ::std::boxed::Box::new($make));
        }
    };
}

thread_local! {
    static SERVER: RefCell<Option<Box<dyn Server>>> = RefCell::new(None);
}

#[doc(hidden)]
pub fn __dynapp_call(make: impl FnOnce() -> Box<dyn Server>) {
    let input = transport::read_input();
    let reply = dispatch_with(make, &input);
    transport::write_output(&reply);
}

/// Runs one agent call (`{"kind","input"}`) and returns the reply envelope.
/// Native tests call it directly.
pub fn dispatch_with(make: impl FnOnce() -> Box<dyn Server>, input: &[u8]) -> Vec<u8> {
    SERVER.with(|cell| {
        let mut slot = cell.borrow_mut();
        let server = slot.get_or_insert_with(make);
        let envelope = match run(server.as_mut(), input) {
            Ok(result) => json!({ "ok": true, "result": result }),
            Err(error) => json!({ "ok": false, "error": error }),
        };
        serde_json::to_vec(&envelope).unwrap_or_else(|_| br#"{"ok":false,"error":{"message":"unserializable reply"}}"#.to_vec())
    })
}

fn input_of<T: DeserializeOwned>(input: Value, what: &str) -> Result<T, Error> {
    serde_json::from_value(input).map_err(|e| Error::coded("Internal", format!("invalid {what} input: {e}")))
}

fn run(server: &mut dyn Server, input: &[u8]) -> Result<Value, Error> {
    #[derive(Deserialize)]
    struct Call {
        kind: String,
        #[serde(default)]
        input: Value,
    }
    let call: Call = serde_json::from_slice(input).map_err(|e| Error::coded("Internal", format!("invalid call: {e}")))?;
    match call.kind.as_str() {
        "check" => {
            let mut shape = json!({ "handle": true, "assistant": server.assistant().is_some() });
            let features = server.features();
            if features != json!({}) { shape["features"] = features; }
            if server.websocket_enabled() { shape["websocket"] = json!(true); }
            Ok(shape)
        },
        "ws" => {
            let event: WsEvent = input_of(call.input, "ws")?;
            let open = event.event == "open";
            let reply = server.websocket(event)?.unwrap_or(WsReply { accept: open, ..Default::default() });
            Ok(serde_json::to_value(reply)?)
        }
        "handle" => {
            #[derive(Deserialize)]
            struct Args {
                #[serde(default)]
                req: Request,
                #[serde(default)]
                ctx: Context,
            }
            let args: Args = input_of(call.input, "handle")?;
            let response = server.handle(args.req, args.ctx)?;
            Ok(serde_json::to_value(response)?)
        }
        "hook" => {
            if call.input["name"] == "onTick" {
                let ctx: TickContext = input_of(call.input["ctx"].clone(), "tick")?;
                return Ok(if server.on_tick(ctx)? { json!({ "pause": true }) } else { Value::Null });
            }
            #[derive(Deserialize)]
            struct Args {
                name: String,
                #[serde(default)]
                ctx: HookContext,
            }
            let args: Args = input_of(call.input, "hook")?;
            match args.name.as_str() {
                "onInstall" => server.on_install(args.ctx)?,
                "onJob" => return Ok(json!({"afterMs":server.on_job(args.ctx)?})),
                "onStart" => server.on_start(args.ctx)?,
                _ => {}
            }
            Ok(Value::Null)
        }
        "assistant" => Ok(match server.assistant() {
            Some(assistant) => {
                let mut meta = serde_json::to_value(assistant)?;
                meta["customRoutes"] = json!(server.custom_routes());
                meta["structuredCompletion"] = json!(server.structured_completion());
                meta["deleteSession"] = json!(true);
                meta["skills"] = json!(server.skills());
                meta["prepare"] = json!(true);
                meta["complete"] = json!(true);
                meta
            },
            None => Value::Null,
        }),
        "deleteSession" => {
            server.delete_session(input_of(call.input["user"].clone(), "deleteSession")?, input_of(call.input["sessionId"].clone(), "deleteSession")?)?;
            Ok(Value::Null)
        },
        "complete" => Ok(json!(server.complete(input_of(call.input["reply"].clone(), "complete")?, input_of(call.input["ctx"].clone(), "complete")?)?)),
        "prepare" => server.prepare(input_of(call.input["ctx"].clone(), "prepare")?),
        "tool" => {
            #[derive(Deserialize)]
            struct Args {
                name: String,
                #[serde(default)]
                args: Value,
                #[serde(default)]
                ctx: Context,
            }
            let args: Args = input_of(call.input, "tool")?;
            server.call_tool(&args.name, args.args, args.ctx)
        }
        other => Err(Error::coded("Internal", format!("unknown dispatch {other}"))),
    }
}
