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
