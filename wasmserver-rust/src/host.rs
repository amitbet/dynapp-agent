//! Host APIs. Each needs its `server.permissions` entry in app.json, except
//! config, log, uuid and the crypto functions (use [`call`] for those).

use crate::{base64, Error};
use serde::{de::DeserializeOwned, Deserialize, Serialize};
use serde_json::{json, Map, Value};
use std::collections::HashMap;

#[cfg(not(target_arch = "wasm32"))]
pub use crate::transport::set_test_host;

/// Runs any host API by name and decodes its result, for example
/// `call::<String>("crypto.sha256", &json!({"data": b64}))`.
pub fn call<T: DeserializeOwned>(op: &str, args: &Value) -> Result<T, Error> {
    let payload = serde_json::to_vec(args)?;
    let reply = crate::transport::call(op, &payload);
    #[derive(Deserialize)]
    struct Reply {
        #[serde(default)]
        result: Value,
        error: Option<Error>,
    }
    let reply: Reply = serde_json::from_slice(&reply).map_err(|e| Error::coded("Internal", format!("invalid host reply: {e}")))?;
    if let Some(error) = reply.error {
        return Err(error);
    }
    serde_json::from_value(reply.result).map_err(|e| Error::coded("Internal", format!("decoding {op} result: {e}")))
}

/// The server's private SQLite database (FTS5 available). Requires
/// `server.store`.
pub mod db {
    use super::*;

    #[derive(Debug, Clone, Copy, Default, Deserialize)]
    #[serde(rename_all = "camelCase")]
    pub struct ExecResult {
        pub changes: i64,
        pub last_insert_rowid: i64,
    }

    /// Runs a statement that returns no rows.
    pub fn exec(sql: &str, params: &[Value]) -> Result<ExecResult, Error> {
        call("db.exec", &json!({ "sql": sql, "params": params }))
    }

    /// Returns rows as objects keyed by column name.
    pub fn query(sql: &str, params: &[Value]) -> Result<Vec<Map<String, Value>>, Error> {
        query_as(sql, params)
    }

    /// Decodes the rows into `T`.
    pub fn query_as<T: DeserializeOwned>(sql: &str, params: &[Value]) -> Result<Vec<T>, Error> {
        let rows: Option<Vec<T>> = call("db.query", &json!({ "sql": sql, "params": params }))?;
        Ok(rows.unwrap_or_default())
    }
}

/// Binary storage under keys matching `[A-Za-z0-9._-]{1,128}`. Requires
/// `server.blobs`; the quota is enforced.
pub mod blobs {
    use super::*;

    #[derive(Debug, Clone, Default, Deserialize)]
    pub struct BlobInfo {
        pub key: String,
        pub size: i64,
    }

    #[derive(Debug, Clone, Default)]
    pub struct Blob {
        pub data: Vec<u8>,
        pub mime: String,
        pub size: i64,
    }

    #[derive(Debug, Clone, Copy, Default, Deserialize)]
    #[serde(rename_all = "camelCase")]
    pub struct Usage {
        pub bytes: i64,
        pub quota_bytes: i64,
    }

    pub fn put(key: &str, data: &[u8], mime: &str) -> Result<BlobInfo, Error> {
        call("blobs.put", &json!({ "key": key, "base64": base64::encode(data), "mime": mime }))
    }

    /// The blob, or `None` when there is none.
    pub fn get(key: &str) -> Result<Option<Blob>, Error> {
        #[derive(Deserialize)]
        struct Stored {
            base64: String,
            #[serde(default)]
            mime: String,
            #[serde(default)]
            size: i64,
        }
        let stored: Option<Stored> = call("blobs.get", &json!({ "key": key }))?;
        stored
            .map(|s| {
                let data = base64::decode(&s.base64).ok_or_else(|| Error::coded("Internal", "invalid blob data"))?;
                Ok(Blob { data, mime: s.mime, size: s.size })
            })
            .transpose()
    }

    /// Removes the blob; a missing blob is not an error.
    pub fn delete(key: &str) -> Result<(), Error> {
        call::<Value>("blobs.delete", &json!({ "key": key })).map(|_| ())
    }

    pub fn usage() -> Result<Usage, Error> {
        call("blobs.usage", &json!({}))
    }
}

/// Finds and redacts passwords and keys. Requires `server.secrets`.
pub mod secrets {
    use super::*;

    /// `start` and `end` are UTF-16 code-unit offsets (JavaScript string
    /// indices), not byte offsets; pass spans back to [`redact`] unchanged.
    #[derive(Debug, Clone, Default, Deserialize, Serialize)]
    pub struct SecretSpan {
        pub start: i64,
        pub end: i64,
        pub kind: String,
        pub source: String,
    }

    pub fn scan(text: &str) -> Result<Vec<SecretSpan>, Error> {
        call("secrets.scan", &json!({ "text": text }))
    }

    /// Replaces each secret with `[secret:<kind>]`; `None` scans first.
    pub fn redact(text: &str, spans: Option<&[SecretSpan]>) -> Result<String, Error> {
        let args = match spans {
            Some(spans) => json!({ "text": text, "spans": spans }),
            None => json!({ "text": text }),
        };
        call("secrets.redact", &args)
    }
}

/// HTTPS requests to `server.net` connect entries. Requires `server.net`.
pub mod net {
    use super::*;

    #[derive(Debug, Clone, Default, Serialize)]
    #[serde(rename_all = "camelCase")]
    pub struct NetRequest {
        pub url: String,
        #[serde(skip_serializing_if = "String::is_empty")]
        pub method: String,
        #[serde(skip_serializing_if = "HashMap::is_empty")]
        pub headers: HashMap<String, String>,
        #[serde(skip_serializing_if = "Option::is_none")]
        pub body: Option<String>,
        #[serde(skip_serializing_if = "Option::is_none")]
        pub body_base64: Option<String>,
        #[serde(skip_serializing_if = "Option::is_none")]
        pub timeout_ms: Option<u64>,
    }

    #[derive(Debug, Clone, Default, Deserialize)]
    #[serde(default, rename_all = "camelCase")]
    pub struct NetResponse {
        pub status: u16,
        pub headers: HashMap<String, String>,
        pub body: Option<String>,
        pub body_base64: Option<String>,
    }

    impl NetResponse {
        pub fn bytes(&self) -> Option<Vec<u8>> {
            match (&self.body_base64, &self.body) {
                (Some(encoded), _) => base64::decode(encoded),
                (None, Some(text)) => Some(text.clone().into_bytes()),
                _ => Some(Vec::new()),
            }
        }
    }

    pub fn request(req: &NetRequest) -> Result<NetResponse, Error> {
        call("net.request", &serde_json::to_value(req)?)
    }
}

/// The owner's settings with defaults applied, secret values included.
pub fn config() -> Result<Map<String, Value>, Error> {
    let values: Option<Map<String, Value>> = call("config.get", &json!({}))?;
    Ok(values.unwrap_or_default())
}

/// Writes to the server log. `level` is debug, info, warn or error.
pub fn log(level: &str, message: &str) {
    let _ = call::<Value>("log", &json!({ "level": level, "message": message }));
}

/// A random UUID.
pub fn uuid() -> Result<String, Error> {
    call("uuid", &json!({}))
}

/// Read-only access to the owner's folders (`server.files`). Paths are
/// absolute host paths; anything outside a root fails with code
/// `PermissionDenied`.
pub mod fs {
    use super::*;

    #[derive(Debug, Clone, Default, Deserialize)]
    #[serde(default, rename_all = "camelCase")]
    pub struct FileInfo {
        pub name: String,
        pub path: String,
        pub is_dir: bool,
        pub size: i64,
        pub mtime_ms: i64,
        pub ctime_ms: i64,
    }

    #[derive(Debug, Clone, Default, Deserialize)]
    #[serde(default)]
    pub struct Root {
        pub path: String,
        pub name: String,
    }

    pub fn roots() -> Result<Vec<Root>, Error> {
        let roots: Option<Vec<Root>> = call("fs.roots", &json!({}))?;
        Ok(roots.unwrap_or_default())
    }

    /// Lists a folder (at most 10 000 entries, hidden files included).
    pub fn list(path: &str) -> Result<Vec<FileInfo>, Error> {
        #[derive(Deserialize, Default)]
        #[serde(default)]
        struct Out {
            entries: Vec<FileInfo>,
        }
        let out: Option<Out> = call("fs.list", &json!({ "path": path }))?;
        Ok(out.unwrap_or_default().entries)
    }

    /// `None` when the path does not exist.
    pub fn stat(path: &str) -> Result<Option<FileInfo>, Error> {
        call("fs.stat", &json!({ "path": path }))
    }

    /// Reads up to 1 MiB from `offset`; returns the data and the file size.
    pub fn read(path: &str, offset: i64, length: usize) -> Result<(Vec<u8>, i64), Error> {
        #[derive(Deserialize)]
        struct Out {
            size: i64,
            base64: String,
        }
        let out: Out = call("fs.read", &json!({ "path": path, "offset": offset, "length": length }))?;
        let data = base64::decode(&out.base64).ok_or_else(|| Error::coded("Internal", "invalid base64 from host"))?;
        Ok((data, out.size))
    }
}

fn decode_base64_field(value: Value) -> Result<Vec<u8>, Error> {
    let text = value.get("base64").and_then(Value::as_str).unwrap_or_default();
    base64::decode(text).ok_or_else(|| Error::coded("Internal", "invalid base64 from host"))
}

/// Host ffprobe/ffmpeg on files under a media root (`server.media`). Code
/// `Unavailable` when the tools are not installed.
pub mod media {
    use super::*;

    /// ffprobe JSON (`-show_format -show_streams -show_chapters`).
    pub fn probe(path: &str) -> Result<Value, Error> {
        call("media.probe", &json!({ "path": path }))
    }

    /// A JPEG frame at `at_seconds`, or the attached picture `stream` when
    /// it is >= 0, scaled to `max_width` (0 = original).
    pub fn extract_image(path: &str, at_seconds: f64, stream: i64, max_width: i64) -> Result<Vec<u8>, Error> {
        decode_base64_field(call("media.extractImage", &json!({ "path": path, "atSeconds": at_seconds, "stream": stream, "maxWidth": max_width }))?)
    }

    /// Converts subtitle `stream` (or the external file at `path` when
    /// `stream` < 0) to "vtt", "srt" or "ass".
    pub fn extract_subtitle(path: &str, stream: i64, format: &str) -> Result<Vec<u8>, Error> {
        decode_base64_field(call("media.extractSubtitle", &json!({ "path": path, "stream": stream, "format": format }))?)
    }

    /// Ends a transcode job.
    pub fn stop_transcode(job_id: &str) -> Result<(), Error> {
        call::<Value>("media.stopTranscode", &json!({ "jobId": job_id })).map(|_| ())
    }
}

/// Host image decoding and scaling (no permission beyond the source's).
pub mod image {
    use super::*;

    /// A media path (`server.files`), blob key (`server.blobs`) or bytes.
    #[derive(Debug, Clone, Default, Serialize)]
    pub struct Source {
        #[serde(skip_serializing_if = "String::is_empty")]
        pub path: String,
        #[serde(skip_serializing_if = "String::is_empty")]
        pub blob: String,
        #[serde(skip_serializing_if = "String::is_empty")]
        pub base64: String,
    }

    #[derive(Debug, Clone, Default, Deserialize)]
    #[serde(default)]
    pub struct Info {
        pub width: i64,
        pub height: i64,
        pub mime: String,
    }

    #[derive(Debug, Clone, Default)]
    pub struct Resized {
        pub data: Vec<u8>,
        pub width: i64,
        pub height: i64,
        pub mime: String,
    }

    /// The displayed size (after EXIF orientation) and MIME type.
    pub fn info(source: &Source) -> Result<Info, Error> {
        call("image.info", &json!({ "source": source }))
    }

    /// Scales to fit (0 = unbounded, never enlarged) and encodes "jpeg",
    /// "png" or "webp" (webp may come back as JPEG; see `mime`).
    pub fn resize(source: &Source, max_width: i64, max_height: i64, quality: i64, format: &str) -> Result<Resized, Error> {
        let out: Value = call("image.resize", &json!({ "source": source, "maxWidth": max_width, "maxHeight": max_height, "quality": quality, "format": format }))?;
        Ok(Resized {
            width: out.get("width").and_then(Value::as_i64).unwrap_or_default(),
            height: out.get("height").and_then(Value::as_i64).unwrap_or_default(),
            mime: out.get("mime").and_then(Value::as_str).unwrap_or_default().to_string(),
            data: decode_base64_field(out)?,
        })
    }
}

/// Open WebSocket connections on either listener (`server.websocket`,
/// `server.http.websocket`). Usable from any call, including jobs and ticks.
pub mod ws {
    use super::*;

    /// Queues one text frame.
    pub fn send(conn_id: &str, text: &str) -> Result<(), Error> {
        call::<Value>("ws.send", &json!({ "connId": conn_id, "text": text })).map(|_| ())
    }

    /// Queues one binary frame.
    pub fn send_binary(conn_id: &str, data: &[u8]) -> Result<(), Error> {
        call::<Value>("ws.send", &json!({ "connId": conn_id, "bytes": base64::encode(data) })).map(|_| ())
    }

    /// Queues one frame to each connection in one host call: `text`, or
    /// `bytes` for a binary frame (pass exactly one). Returns the ids that
    /// could not take it (closed, unknown or over their send budget).
    pub fn send_many(conn_ids: &[&str], text: Option<&str>, bytes: Option<&[u8]>) -> Result<Vec<String>, Error> {
        let mut args = json!({ "connIds": conn_ids });
        if let Some(text) = text {
            args["text"] = json!(text);
        }
        if let Some(bytes) = bytes {
            args["bytes"] = json!(base64::encode(bytes));
        }
        let failed: Option<Vec<String>> = call("ws.sendMany", &args)?;
        Ok(failed.unwrap_or_default())
    }

    /// `code` is 1000 or 3000–4999 (0 = 1000).
    pub fn close(conn_id: &str, code: u16) -> Result<(), Error> {
        let args = if code == 0 { json!({ "connId": conn_id }) } else { json!({ "connId": conn_id, "code": code }) };
        call::<Value>("ws.close", &args).map(|_| ())
    }

    pub fn list() -> Result<Vec<String>, Error> {
        let ids: Option<Vec<String>> = call("ws.list", &json!({}))?;
        Ok(ids.unwrap_or_default())
    }
}
