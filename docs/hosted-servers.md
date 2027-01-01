# Hosted DynApp servers

A hosted server is a Phase 3a DynApp-aware server (see `docs/mesh-network.md`
in the dynapp repository) whose application code is one open JavaScript file
or one WebAssembly module from a Dyner store package. This agent downloads it, runs it in a sandbox and
serves it on a loopback port. Clients cannot tell it apart from a native
server: they use `servers.connect` and `appShell.servers.request` as usual.

Code: `shellagent/hosted` (runtime) and `shellagent/hosted_servers.go`
(registry and RPC wiring).

## Package

A schema-v2 `app.json` with a top-level `server` block:

```json
"server": {
  "entry": "server.js",
  "provides": [{ "api": "amit-bet/notes", "v": 1 }],
  "apps": ["amit-bet/notes"],
  "permissions": [
    { "permission": "server.store",   "reason": "…at least 20 characters…" },
    { "permission": "server.blobs",   "reason": "…", "quotaMB": 4096 },
    { "permission": "server.secrets", "reason": "…" },
    { "permission": "server.agent",   "reason": "…", "providers": ["claude", "codex"] },
    { "permission": "server.net",     "reason": "…", "connect": ["https://api.example.com/v1/"] }
  ],
  "config": [
    { "key": "agentProvider", "type": "enum", "values": ["claude", "codex"], "default": "claude", "label": "AI agent" },
    { "key": "apiKey", "type": "secret", "label": "API key" }
  ]
}
```

`hosted.ParseSpec` / `hosted.ParsePackage` validate it: `runtime` `js`
(default) or `wasm`; a relative entry without `..` ending in `.js` or
`.wasm` to match; 1–8 `provides` (API id regex, `v ≥ 1`); ≤ 8 `apps`;
known permissions with reasons of 20–400 characters, `quotaMB` 1–65536
(default 1024) only on `server.blobs`, `providers` ⊆ {claude, codex} only
on `server.agent`, `connect` (https origins or path prefixes) and
`configKeys` (owner origins, below) only on `server.net`; ≤ 32 config fields with keys `^[a-zA-Z][a-zA-Z0-9_]{0,39}$`
and types `string`, `number`, `boolean`, `enum` (with `values`) or
`secret`. Optional `memoryMB` (128–1024) and `tick` (`{hz}`, 1–60) are
covered in [Real-time servers](#real-time-servers-ticks-binary-websockets-memory)
(`manifest_realtime.go`).

## Install and lifecycle

`install` reads `GET <dyner>/api/v1/apps/<owner>/<app>`, takes
`latestRevision` (else `revisions[0]`), validates `manifest.server`, and
downloads the entry file:

1. from the revision's `runnable_url` content archive, verified against
   `runnable_sha256` (the same check `apphost` applies), when present;
2. otherwise from `<dyner>/api/v1/client/apps/<owner>/<app>/content/<revision>/<entry>`.

The Dyner account token is sent only to the Dyner origin. The entry's
sha256 is stored in `install.json`.

```
<stateDir>/hosted-servers/<owner>/<app>/
  install.json   {storeId, revisionId, version, manifest, enabled, autoUpdate?, installedAt, updatedAt, port, instanceId, entrySha256}
  code/<entry>
  data/          dynapp-server-key.pem, db.sqlite, blobs/, assistant/
  config.json    {values:{…}} (0600)
  logs/server.log (JSON lines, rotated at 5 MB, keeps server.log.1 and .2)
```

- The port is picked once from 9100–9199 and kept across updates, restarts
  and an uninstall with `keepData`.
- `update` keeps `data/`, `config.json`, the port, the enabled flag and the
  auto-update setting.
- Auto-update is on by default (a missing `autoUpdate` counts as on). The
  agent checks Dyner a few minutes after it starts and then every 6 hours,
  and runs `update` for each server whose installed revision is no longer the
  latest. `setAutoUpdate` turns it off per server.
- `uninstall` removes `code/` and `install.json`; `keepData: false` removes
  the whole directory.
- `onInstall(ctx)` runs once after an install or update, `onStart(ctx)` on
  every start.
- Enabled installs start with the agent and all servers stop on shutdown.
- Statuses: `installing`, `starting`, `running`, `restarting`, `stopped`,
  `crashed`.

## Sandbox

Both runtimes implement one `sandbox` interface (`Start`, `Call(kind,
input)`, `Close`, `Alive`, `MemoryBytes`) and call the same
`hostAPI.dispatch`, so permissions, quotas, limits, restarts and the
assistant are shared. This section describes the JavaScript runtime; see
[Wasm servers](#wasm-servers-runtime-wasm) for the other.

One QuickJS runtime per server (128 MB, or `server.memoryMB`), calls serialized. Data crosses the
boundary as JSON through a single Go binding; a prelude builds `host.*` and
`console`. QuickJS's `std`, `os`, `print` and timer globals are removed, and
the runtime's WASI root is a directory that does not exist, so even a
dynamic `import("qjs:std")` sees no files. The entry is evaluated as a
classic script in strict mode.

Each call may use **10 s of JavaScript execution**. Time spent blocked in a
host API (`host.net.request`, a model-backed `host.secrets.scan`,
`host.crypto.*` such as a 600 000-iteration PBKDF2) does not count; a call's wall clock is capped at 3 minutes. A call that runs out is
cancelled by tearing the runtime down; the agent rebuilds it (status
`restarting`, `onStart` runs again, in-memory JS state is lost). Five
timeouts or crashes (out of memory, Wasm trap) within 60 s stop the server
as `crashed` until it is restarted.

Host API (errors are JS `Error`s with `.code`; an undeclared permission
throws `PermissionDenied`):

| API | Permission | Notes |
| --- | --- | --- |
| `host.db.exec(sql, params?)` → `{changes, lastInsertRowid}` | `server.store` | modernc SQLite with FTS5, `data/db.sqlite`; params array or named object |
| `host.db.query(sql, params?)` → rows | `server.store` | at most 10 000 rows; `ATTACH`, `VACUUM INTO` and extensions are refused |
| `db.open` / `db.close`, `db.next` / `db.closeCursor`, `conn` / `typed` on `db.exec` / `db.query` | `server.store` | database v2 (`db.v2`): named databases, connection handles, typed values and cursors; see below |
| `host.blobs.put(key, base64, mime?)`, `get`, `delete`, `usage` | `server.blobs` | keys `^[A-Za-z0-9._-]{1,128}$`, quota enforced, 64 MiB per blob |
| `host.secrets.scan(text)`, `host.secrets.redact(text, spans?)` | `server.secrets` | UTF-16 offsets; scanning is pluggable (below) |
| `host.config.get()` | – | defaults applied, secrets included |
| `host.log(level, …args)`, `console.*` | – | to `logs/server.log` and the log ring |
| `host.now()`, `host.uuid()`, `host.randomBase64(n ≤ 1024)` | – | |
| `host.net.request({url, method, headers, body, bodyBase64, timeoutMs})` | `server.net` | URL and every redirect must match `connect` or an owner origin (below); 16 MiB response; ≤ 60 s |
| `host.crypto.*` (below) | – | Go standard library; binary values are standard base64 |

### Background work and large datasets

With `server.jobs`, the host calls `server.onJob({storeId, now})` at startup
even when there are no clients. Return `{afterMs: delay}` to run again, or
null/zero to stop. Positive delays are clamped to 100 ms through 24 hours.
An error retries after one minute. Go uses `OnJob(*HookContext) (int64, error)`.
The hook shares the server instance, watchdog and permissions with requests.
Keep batches short. Save a cursor and due date in SQLite in the same transaction
as each batch. An interrupted batch must be safe to retry. For a multi-week
refresh, check the due date once a day. Keep the old dataset available until
a complete replacement is ready. SQLite storage is separate from blob quota.

- `host.net.download({url,key,maxBytes?})` starts one asynchronous HTTPS GET
  per install. Requires `server.jobs`, `server.net` and `server.blobs`.
  All hops must match `connect` or an owner origin. The ceiling is the smaller of 2 GiB and
  blob quota, with a 30-minute deadline. The agent stages the download on
  disk and checks quota again before replacing the blob. Allow disk space
  for the staging file. Shutdown cancels the transfer.
- `host.net.downloadStatus()` returns `{key,state,bytes,error?}` for the last
  transfer. State is empty after restart, then running, done or failed.
- `host.blobs.read({key,offset,length})` returns `{size,base64}` for up to
  1 MiB from a zero-based byte offset. Use this for files over 64 MiB.
- `host.blobs.zip({key,offset,length})` reads by zero-based entry index and
  returns `{entries:[{name,base64}],next,total}`. Request 1–256 entries.
  Each batch contains at most 2 MiB uncompressed. The index has a 64 MiB
  read budget. Skip an oversized entry explicitly by advancing its index.
  The host never extracts paths. Treat names and data as untrusted.
  Both read operations require only `server.blobs`.

Automatic updates pause when a revision adds permissions, raises blob quota,
or adds allowed destinations or providers. Review the new manifest and
update manually. The authenticated management API remains the authority.

### `host.crypto`

Always available. Every binary argument and result is standard base64
(padding optional on input) and at most 1 MiB decoded. Bad input throws
`InvalidArgument`; a failed authentication check throws `DecryptFailed`.

| Function | Result | Notes |
| --- | --- | --- |
| `sha256(dataB64)` | digest b64 (32 bytes) | |
| `hmacSha256(keyB64, dataB64)` | MAC b64 (32 bytes) | key must not be empty |
| `pbkdf2(password, saltB64, iterations, lengthBytes, hash?)` | key b64 | PBKDF2-HMAC-SHA256, or PBKDF2-HMAC-SHA512 with `hash` `"SHA-512"` (to verify hashes other software made, such as Jellyfin's, natively); agents before 0.1.138 ignore `hash`, so check a known answer before relying on it; `password` is a string (UTF-8, ≤ 4096 bytes); salt 8–1024 bytes; iterations integer 100 000–2 000 000; length 16–64 |
| `aesGcmEncrypt(keyB64, plaintextB64, aadB64?)` | `{iv, ciphertext}` | AES-256-GCM: key 32 bytes; `iv` is a random 12-byte nonce; `ciphertext` is the encrypted bytes followed by the 16-byte tag |
| `aesGcmDecrypt(keyB64, ivB64, ciphertextB64, aadB64?)` | plaintext b64 | same AAD as encryption (absent = empty); `DecryptFailed` on a wrong key, AAD or changed data |
| `sealKeyPair()` | `{publicKey, privateKey}` | P-256: `publicKey` is the 65-byte uncompressed point (`0x04‖X‖Y`); `privateKey` is the raw 32-byte big-endian scalar (not PKCS#8) |
| `seal(publicKeyB64, plaintextB64)` | sealed b64 | ECIES, format below |
| `open(privateKeyB64, sealedB64)` | plaintext b64 | `DecryptFailed` for a wrong key or changed/garbled data; `InvalidArgument` for a malformed private key |
| `timingSafeEqual(aB64, bB64)` | boolean | constant time for equal lengths; different lengths are `false` |
| `utf8ToBase64(text)`, `base64ToUtf8(b64)` | string | the latter throws `InvalidArgument` for non-UTF-8 bytes |

Sealed format, version 1 (`seal`):

| Offset | Size | Field |
| --- | --- | --- |
| 0 | 1 | version `0x01` |
| 1 | 65 | ephemeral P-256 public key, uncompressed |
| 66 | 12 | AES-GCM nonce |
| 78 | n + 16 | AES-256-GCM ciphertext of the n-byte plaintext, then the tag |

The AES key is `HKDF-SHA256(ikm = ECDH(ephemeral, recipient), salt =
ephemeral public key ‖ recipient public key, info = "dynapp-seal-v1")`,
32 bytes; the GCM additional data is bytes 0–65 (version and ephemeral key).
A sealed value is 94 bytes longer than its plaintext.

Crypto time is excluded from the 10 s JavaScript budget like other host
calls; the 3-minute wall clock still bounds a call. Typical use: derive a
key-encryption key with `pbkdf2` (600 000 iterations, 16-byte random salt),
wrap a `sealKeyPair` private key with `aesGcmEncrypt`, `seal` new values to
the public key without the password, and `open` them only after unlocking.
Keep unwrapped keys in JS memory only; they are lost on a restart.

## Wasm servers (`"runtime": "wasm"`)

A server package may ship a WebAssembly module instead of JavaScript, so
servers can be written in Go, Rust or any language that targets WASI
preview 1:

```json
"server": { "runtime": "wasm", "entry": "server.wasm", "provides": [ … ], "permissions": [ … ] }
```

`runtime` is `"js"` (the default) or `"wasm"`; a `js` entry ends in `.js`,
a `wasm` entry in `.wasm`. The entry may be up to 64 MiB.
It may also be gzip data under the same name, up to 96 MiB unpacked: list
`entry.gzip` in `requires` so older agents refuse the package. Everything else is
the same for both runtimes: permissions, config, install and update, the
HTTP surface, `server.handle`/hooks/assistant semantics, the host API
operations, 128 MB of memory (`server.memoryMB` raises it), the 10 s
execution budget (host calls excluded), the 3-minute wall clock,
serialized calls and crash-loop handling.

The agent runs the module with wazero (pure Go, compiled once when the server starts
and reused when the runtime restarts). The module gets WASI clocks,
cryptographic randomness and stdout/stderr (each line goes to the server
log: stdout as `info`, stderr as `warn`). It gets no files, directories,
environment, arguments or sockets. A module that imports anything outside
`wasi_snapshot_preview1` and `dynapp` is refused at start.

The runtime enables the WebAssembly 2.0 features plus wazero's
experimental exception handling (`experimental.CoreFeaturesExceptionHandling`,
the standard `exnref` encoding). C++ built with wasi-sdk
`-fwasm-exceptions -mllvm -wasm-use-legacy-eh=false` can throw and catch;
the legacy `try`/`catch` encoding is not supported.
`shellagent/hosted/testdata/eh/` holds a C++ fixture and its `build.sh`.
wazero v1.12.0's compiler corrupted locals across `try_table`
(tetratelabs/wazero#2504, fixed after that release), so `go.mod` pins a
main-branch commit that has the fix; move to the next tagged release when
there is one.

### ABI v1

The module must be a WASI **reactor**: it exports `_initialize` (run once
per instance) and `dynapp_call()`, and has no `_start`. Go:
`GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared`; Rust:
`crate-type = ["cdylib"]` with `--target wasm32-wasip1`.

Host imports, module `dynapp` (all `i32`):

| Import | Meaning |
| --- | --- |
| `input_len() -> len` | length of the current call's input |
| `input_read(ptr)` | copy the input to `ptr` |
| `output_write(ptr, len)` | set the call's reply |
| `host_call(op, opLen, args, argsLen) -> len` | run host API `op` with JSON `args`; returns the reply length |
| `host_reply(ptr)` | copy the last `host_call` reply to `ptr` |
| `native_*(…) -> i32` | CPU-heavy work on raw buffers ([native operations](#native-operations-nativev1)) |

The guest never exports an allocator: it asks for a length, allocates in
its own heap and asks the host to copy. One `dynapp_call()` handles one
agent call:

- input: `{"kind": K, "input": I}` with `K` one of `check`, `handle`,
  `hook`, `assistant`, `prepare`, `complete`, `tool`:
  - `check`, `I = {}` → `{"handle": bool, "assistant": bool, "features"?: object}`
  - `handle`, `I = {req, ctx}` (as for JS) → the response object
  - `hook`, `I = {name: "onInstall"|"onStart", ctx: {storeId}}` → `null`
  - `hook`, `I = {name:"onJob",ctx:{storeId,now}}` returns `{afterMs}` or `null`
  - `hook`, `I = {name:"onTick",ctx:{storeId,now,dtMs,tick}}` returns `{pause:true}` or `null`
  - `ws`, `I = {event, connId, req?, ctx?, text?, binary?}` → `{accept?, send?, sendBinary?}`
  - `prepare`, `I = {ctx}` returns a provider plan, and `complete`, `I = {reply,ctx}` returns a string (section 5)
  - `assistant`, `I = {}` → `{name, instructions, tools, skills?, prepare?:bool, complete?:bool}` or `null`
  - `tool`, `I = {name, args, ctx}` → any JSON value
- reply: `{"ok": true, "result": R}` or
  `{"ok": false, "error": {"message", "code"?, "stack"?}}`. An error reply
  is an exception: it does not restart the runtime. A trap (a Rust panic, a
  Go `os.Exit`) is a crash, and the runtime restarts. A call that returns
  without `output_write` fails with code `NoReply`.

`host_call` ops are the JS host API names, with a JSON object of arguments,
answered `{"result": R}` or `{"error": {"code", "message"}}`:
`db.exec` / `db.query` `{sql, params}`; `blobs.put` `{key, base64, mime}`,
`blobs.get` / `blobs.delete` `{key}`, `blobs.usage` `{}`; `secrets.scan`
`{text}`, `secrets.redact` `{text, spans?}`; `config.get` `{}`; `log`
`{level, message}`; `uuid` `{}`; `randomBase64` `{n}`; `net.request` (the
JS options object), `net.download`, `net.downloadStatus`, `blobs.read`, `blobs.zip` (see background work above); `crypto.sha256` `{data}`, `crypto.hmacSha256` `{key,
data}`, `crypto.pbkdf2` `{password, salt, iterations, length, hash?}`,
`crypto.aesGcmEncrypt` `{key, plaintext, aad?}`, `crypto.aesGcmDecrypt`
`{key, iv, ciphertext, aad?}`, `crypto.sealKeyPair` `{}`, `crypto.seal`
`{publicKey, plaintext}`, `crypto.open` `{privateKey, sealed}`,
`crypto.timingSafeEqual` `{a, b}`, `crypto.utf8ToBase64` `{text}`,
`crypto.base64ToUtf8` `{data}`; database v2 `db.open` `{main?, attach?,
readOnly?}`, `db.close` `{conn}`, `db.next` / `db.closeCursor` `{cursor}`,
and `conn`, `typed`, `pageRows` on `db.exec` / `db.query`. Permissions are checked exactly as for JS.
`fs.read` also takes `raw: true`: the reply is then not JSON but a zero byte,
the file's size (`u64`, little-endian) and the bytes, which saves the guest a
slow JSON and base64 decode. Errors stay JSON.
`db.query` and `db.next` take `raw: true` too and reply with
[binary rows](contract-db-v2.md#binary-rows-raw).
With `raw: true`, `blobs.get`, `blobs.read`, `image.resize`,
`media.extractImage` and `media.extractSubtitle` reply with a zero byte, a
`u32` length, that much JSON (the reply's fields without `base64`) and the
bytes (capability `calls.data`). A missing blob is still JSON `null`.
`blobs.put` takes its arguments in the same form: a zero byte, a `u32` length,
`{key, mime?}` and the bytes. The Go SDK does all of this itself: 5 MiB from
`Blobs.Get` takes 4 ms instead of 450 on an M1 Pro. JavaScript servers cannot
ask for raw replies.
Secret spans are UTF-16 code-unit offsets in both runtimes.

### Native operations (`native.v1`)

WebAssembly runs hashing, encryption and compression 3 to 170 times slower
than native code. These imports of module `dynapp` do that work in the agent.
They take pointers into the guest's memory instead of JSON, so a call costs
well under a microsecond and pays off for short inputs too. They need no
permission and work the same in per-call and service mode, from any language
that can declare a Wasm import. List `native.v1` in `server.requires`: a
module that imports a missing function does not start.

All parameters and results are `i32`; `in, inLen` is a pointer and a length.

| Import | Result |
| --- | --- |
| `native_hash(alg, in, inLen, out, outCap)` | digest length |
| `native_hash_start(alg, state, stateCap)` | state length |
| `native_hash_write(alg, state, stateLen, in, inLen)` | state length; updates `state` in place |
| `native_hash_sum(alg, state, stateLen, out, outCap)` | digest length; `state` is unchanged |
| `native_hmac(alg, key, keyLen, in, inLen, out, outCap)` | MAC length |
| `native_crc32(polynomial, crc, in, inLen)` | 0; continues the `u32` that `crc` points to (start with 0) |
| `native_aead_seal(alg, key, keyLen, nonce, nonceLen, aad, aadLen, in, inLen, out, outCap)` | ciphertext length, `inLen` + 16 |
| `native_aead_open(…the same…)` | plaintext length |
| `native_verify(alg, key, keyLen, message, messageLen, sig, sigLen)` | 1 when the signature is valid, 0 when not |
| `native_compress(format, level, in, inLen, out, outCap)` | compressed length |
| `native_decompress(format, in, inLen, out, outCap)` | decompressed length |

- `alg` of hashes and HMAC: 1 MD5, 2 SHA-1, 3 SHA-256, 4 SHA-512. A `state`
  buffer of 512 bytes fits any of them. Treat its contents as opaque and
  don't store them: they may change with the agent.
- `polynomial`: 1 IEEE (zip, gzip, PNG), 2 Castagnoli.
- `alg` of `native_aead_*`: 1 AES-GCM with a 16, 24 or 32-byte key, a 12-byte
  nonce and the 16-byte tag after the ciphertext. The guest picks the nonce
  and must never reuse one with the same key. `out` may be `in` itself, but
  must not overlap it otherwise.
- `alg` of `native_verify`: 1 ES256 (64-byte r‖s), 2 RS256 (PKCS #1 v1.5),
  3 Ed25519. `key` is the public key as PKIX DER (the bytes of a
  `PUBLIC KEY` PEM block).
- `format`: 1 raw deflate (zip entries), 2 zlib, 3 gzip. `level`: 0 to 9, or
  -1 for the default. `native_decompress` checks the format's checksum.
- Negative results: -1 invalid data, key or failed authentication; -2 `out`
  is too small (allocate more and call again); -3 unknown algorithm, format
  or level. A pointer outside linear memory traps.

The time counts towards the call's 10 s budget, and in service mode the guest
waits, so split work on tens of megabytes. Slow password hashing stays in
`crypto.pbkdf2`, which runs beside the guest in service mode.

Go: package `wasmserver/native` (`Sum256`, `SHA256.New`, `HMAC`, `CRC32`,
`NewAESGCM`, `ES256.Verify`, `Compress`, `Decompress`, `ReadZipFile`). Outside
the agent it uses the standard library, so tests run natively.

### SDKs

- Go: `github.com/amitbet/dynapp-agent/wasmserver` (register with
  `wasmserver.Serve` from `init`; a reactor never runs `main`). Typed
  `DB`, `Blobs`, `Secrets`, `Net`, `Config`, `Log`, `UUID`, and `Call` for
  any other op. A Go panic in a handler becomes a `Panic` error reply.
  Example: `wasmserver/example`.
- Rust: crate `dynapp-wasmserver` in `wasmserver-rust/` (implement
  `Server`, then `export_server!(…)`). Panics abort the instance, so return
  `Error` instead. Example: `wasmserver-rust/examples/items.rs`.

Both SDKs run handlers natively for unit tests (`wasmserver.TestHost` /
`host::set_test_host`).

Both also cover the public-HTTP and media surface below: Go `FS`, `Media`,
`Image`, `WS`, `Response.File/Blob/Asset/Transcode`, `Server.WebSocket`;
Rust `host::fs`, `host::media`, `host::image`, `host::ws`,
`Response::file/blob/asset/transcode`, `Server::websocket`. Real-time
additions: Go `Server.Tick`, `WSEvent.Binary`, `WSReply.SendBinary`,
`WS.SendBinary/SendMany/SendManyBinary`; Rust `Server::on_tick`,
`WsEvent.binary`, `WsReply.send_binary`, `host::ws::send_binary/send_many`.

### Service mode (`"service": true`)

With `"service": true` (capability `wasm.service`, Wasm only, not with
`isolatedJobs`) the agent keeps one instance running for the life of the
server instead of calling the module once per call. Every call (request,
hook, tick, WebSocket event, assistant call) becomes an event that the
guest handles concurrently; host calls are asynchronous and many run in
parallel; goroutines and timers keep running between requests. The
execution budget (10 s) caps guest execution between yields (host calls,
idling; Go guests call `wasmserver.Yield()` in long CPU loops) rather than a whole call, and each event has a 3-minute reply
deadline that fails only that event. A trap, a returning serve loop or an
exceeded budget fails every event in flight and restarts the runtime
(crash-loop rules as usual). Limits: 64 events and 256 host ops in flight,
32 host ops executing at once. `parallelGet` is ignored in service mode.

The module exports `dynapp_serve()` and imports `host_start`, `host_done`
and `host_result` besides ABI v1; completions ring the `/dynapp/events`
device, and the agent's `poll_oneoff` lets the guest sleep until one
arrives. Go: add `import _ "github.com/amitbet/dynapp-agent/wasmserver/service"`.
The full contract, including the wire protocol for other SDKs, is in
[contract-service-mode.md](contract-service-mode.md).

## HTTP surface

On `127.0.0.1:<port>`:

- `/.well-known/dynapp-server` and `/challenge`: serverkit, no auth.
- `GET /health`: `{ok, name, version, instanceId, runtime, agentVersion, features:{dynappServer, hosted, assistant, secretScan, wasmRuntime, backgroundJobs, assistantSubmit}}`.
  Optional static `server.features` holds at most 64 public booleans. Host keys take priority.
- `/_mcp/*`: only when `server.agent` is declared and an assistant runtime
  is plugged in; loopback peers only, the assistant checks its per-run token.
- `/v1/assistant/*` (with `server.agent`): authenticated, then the assistant
  handler with the user in `hosted.AssistantIdentityFrom(ctx)`; 501 without
  an assistant runtime.
- Everything else: serverkit `Middleware` (server-scoped token, `api` among
  `provides`), then `server.assets` mounts, then `server.handle(req, ctx)`.

A server with `server.http` also gets a public listener with the same
well-known, health and MCP routes and no serverkit authentication for the
rest (see "Public HTTP, media folders and host-streamed bodies").

`req = {method, path, query, headers, body, bodyBase64}` (headers lower-case
without `authorization`/`cookie`; `audio/*`, `image/*`, `video/*`,
`application/octet-stream` and other binary or non-UTF-8 bodies arrive as
`bodyBase64`; 16 MiB limit). `ctx = {user:{sub,email,name,role,authTime,amr}, api,
requestId}`. `user.authTime` (milliseconds since the epoch) and `user.amr`
(for example `["google"]`) come from the identity token's optional
`auth_time`/`amr` claims, which Dyner adds after a step-up sign-in ("sign in
with Google again"); without them `authTime` is `null` and `amr` is `[]`.
Check both (for example `authTime` within the last 5 minutes and `amr`
including `"google"`) before acting on fresh proof. The response is `{status?, headers?, json? | body? |
bodyBase64?}`. A JS exception answers 500 (details in the server log), a
timeout 504.

### Assistant skills and turns

Declare `assistant.skills` as an array of `{id,description,instructions,tools}`.
The providers route lists skills. A session accepts `purpose`, `skills` and
`analysisId`. When skills are declared, omitting the list selects the purpose
as a single skill. Messages and redirects can replace the selection. The
host validates IDs, combines instructions, and enforces the union of tool
names on provider configuration, MCP discovery and calls. With no declared
skills, existing servers keep their full tool list. Skills are user choices,
so enforce access to records in each tool.

A message may include `context` (up to 512 KiB of JSON) and `imageId`.
The host includes context as untrusted prompt data. Hooks and tools receive
`ctx.user` and `ctx.turn`, with `sessionId,runId,purpose,skills,analysisId,
provider,context,imageId`. Assistant turns carry no fresh sign-in proof.

- Optional `assistant.prepare(ctx)` returns an object with optional
  `instructions,model,effort,schema,images,ephemeral`. Resolve imageId and
  analysisId against the user's data before returning any private blob keys.
  Never forward raw client keys. Image access needs `server.blobs`. The
  host accepts up to four JPEG, PNG or WebP files of at most 16 MiB each.
  Codex gets temporary files and Claude receives stream JSON. Ephemeral
  turns disable provider session persistence and use hosted history.
  Deleting a hosted session removes local hosted history. It does not purge
  the provider's own persistent records.
- The host forwards schema to the provider and checks JSON syntax.
  Optional `assistant.complete(reply,ctx)` must return a nonempty string.
  Validate the domain schema and commit results here. An error fails the run.
- A tool may return `{"$result":value,"$events":[{"name":"proposal","data":{}}]}`.
  Only the result is sent to the model. Up to 16 events in a 256 KiB envelope
  are appended as `server.<name>` to that run's normal event log.
- With `server.agent.submit` in addition to `server.agent`, a signed-in POST
  handler may return `{submit:{sessionId,message:{requestId,text,context?,imageId?}}}`.
  The host delegates to the existing message endpoint as the original caller
  after the sandbox returns. Ownership, idempotency, cancellation and run
  limits apply. Jobs cannot impersonate users or launch assistant turns.

## RPC: `hostedServers`

Permission `servers.manage` (very high, never suggested). Shared (scoped)
sockets cannot call it. Calls run off the socket's read loop.

| method | params | result |
| --- | --- | --- |
| `list` | – | `{servers:[entry]}` |
| `install` / `update` | `{storeId}` | entry |
| `uninstall` | `{storeId, keepData?: true}` | `{ok:true}` |
| `start` / `stop` / `restart` | `{storeId}` | entry |
| `setEnabled` | `{storeId, enabled}` | entry |
| `setAutoUpdate` | `{storeId, enabled}` | entry |
| `logs` | `{storeId, after?, limit?: 200}` | `{entries:[{seq,time,level,message}], next}` |
| `getConfig` | `{storeId}` | `{schema, values (no secrets), secretsSet}` |
| `setConfig` | `{storeId, values}` (`null` resets a key) | same; a running server restarts |
| `status` | `{storeId}` | entry + `{memoryBytes, requests, errors, assistant:{active}}` |

`entry = {storeId, name, version, revisionId, instanceId, port, status,
enabled, autoUpdate, startedAt, lastError, provides, icon}`. Log sequence numbers start
again after an agent restart; a cursor beyond the newest entry starts over.

## Extension points

Secret scanning and the agent-based assistant are separate components. Plug
them in with one line, either per agent (`shellagent.Server.HostedSecretScanner`,
`shellagent.Server.HostedAssistantFactory`) or process-wide from an `init`:

```go
hosted.RegisterSecretScanner(scanner)          // hosted.SecretScanner
hosted.RegisterAssistantFactory(factory)       // hosted.AssistantFactory
```

Without a scanner `host.secrets.scan` finds nothing (`redact` with explicit
spans still works; `hosted.RedactSpans` is the shared implementation).
Without an assistant factory `/v1/assistant/*` answers 501. The factory
receives `hosted.AssistantOptions` with a `Runner` that lists
`server.assistant.tools` and runs them in the sandbox with `ctx.user`
(`authTime` is always `null` and `amr` `[]` there: tool calls never carry
step-up proof); when
the server declares `server.secrets`, every string in a tool result is
passed through the scanner's redaction before it is returned.

### Optional assistant integration

An assistant can set `customRoutes: true` to send unmatched authenticated
`/v1/assistant/` routes to its normal handler. Host routes retain precedence.
The original message is available in `ctx.turn.text`. With `structuredCompletion:
true`, the completion hook returns a JSON-encoded object containing a nonempty
`reply` string plus server-defined event data (2 MiB total). The host supplies
`provider` and `tools`. An optional `deleteSession({user,sessionId})` hook runs
after the host checks ownership and inactivity, before deleting local history.
Make it idempotent. An error prevents deletion.

### Runtime requirements

Optional fields inside the server block are `minAgentVersion` (a three-part numeric version, for example `"0.1.133"`) and `requires` (an array of capability names). The agent checks them before fetching the runnable, before replacing an existing installation and on startup. An unknown or development agent version cannot meet a declared minimum. Older agents that predate these fields can ignore them. Upgrade the agent before relying on these checks.

Use the owner-only hostedServers.runtimeInfo RPC to discover the agent version and capabilities. These include runtime.js, runtime.wasm, jobs.isolated, snapshots.v1, snapshots.v2, db.v2, db.functions, blobs.read, blobs.zip, net.download, net.ownerOrigins, net.originList, net.redirects, entry.gzip, fs.wasi, fs.watch, fs.links, fs.space, server.tick, ws.binary, wasm.service, native.v1, available server permission names and assistant features. Requiring a capability never grants it. Declare permissions separately.

### Isolated background jobs

With `server.jobs` granted, set `server.isolatedJobs` to true for a dedicated instance of the same JS or Wasm entry. The foreground runs onInstall and onStart. The worker starts after those hooks and runs only onJob with its own globals, memory limit, watchdog and SQLite connection. A failed worker is discarded and retried independently. Both instances share the same blob namespace, quota, download state and committed database. Existing jobs default to shared execution.

Store progress and cache versions in SQLite. Read them from foreground handlers when needed. Finish transactions within a batch and keep write locks short because SQLite still serializes writers. Budget for a second sandbox while the worker is active.

### Portable data snapshots

The hostedServers management RPCs require servers.manage on an owned device. backup takes a storeId and returns a snapshot descriptor. snapshots lists descriptors for that store. restore takes storeId and snapshotId and returns the previous data snapshot. Running instances briefly stop for backup or replacement, interrupting active requests and provider turns. Stopped instances stay stopped. A failed restore startup rolls back the directory swap.

Archives are private, unencrypted ZIP files under StateDir/hosted-snapshots/owner/app/<sha256>.zip. They include SQLite, committed blobs and assistant sessions and events. They exclude code, logs, raw configuration, provider resume handles, in-flight downloads, machine identity and the `server.disk` folder (`data/disk`, kept in place across a restore; see below). Keep them protected and remove old archives when no longer needed. Uninstalling a server leaves its backups in place.

A descriptor with `settings: true` indicates a format 2 archive. Its header contains typed, non-secret configuration values, including local paths. Both machines need an agent that reads format 2. Format 1 archives restore only data. The destination validates compatible settings against its manifest before startup and rolls them back with the data on failure. Secret fields, LAN switches and network origin grants stay local. Restore returns `{previous, settings}`. The optional review includes `skipped` and `missingSecrets` labels and `suggestions` with key, label and value for available local folders or tools. Ask the owner before applying each suggestion through setConfig. Settings panel actions are never replayed. Servers must declare credentials as secret fields and keep sensitive information out of ordinary preferences.

From capability `snapshots.v2`, `snapshots` returns `{snapshots, folder}` newest first, `reason: "restore"` marks the safety copy a restore made, and an archive can move between machines through the RPC:

- `readSnapshot {storeId, snapshotId, offset, length}` returns `{offset, size, base64}`, at most 1 MiB per call.
- `beginSnapshotUpload {storeId, size}` returns `{uploadId}`. `writeSnapshotUpload {storeId, uploadId, offset, base64}` appends at most 1 MiB, in order, and returns `{received}`; repeating the last chunk is harmless. `finishSnapshotUpload {storeId, uploadId}` checks the archive and returns its descriptor without restoring it. `cancelSnapshotUpload` drops it. One upload per server, dropped after an idle hour when another begins or when the agent stops.
- `deleteSnapshot {storeId, snapshotId}` removes one archive.

A snapshot restores onto the version that made it or a newer one (before `snapshots.v2`: only the same version). The server migrates older data in `onInstall`/`onStart` as it does after an update, so keep migrations from every released version. If it fails to start, the previous data comes back. A snapshot from a newer version is refused.

To migrate, install the server on the destination, download the archive from the source, upload it there, then restore it by ID. Only restore trusted archives. The destination keeps its own signing key, configuration and grants. Select or share that instance separately. Snapshot restore replaces data in full and does not merge concurrent changes.

### Database v2 (`db.v2`)

`server.store` may declare up to 8 extra SQLite databases,
`"databases": ["catalog", "curation"]`, stored as
`data/databases/<name>.sqlite` and included in snapshots. Adding a name
pauses automatic updates. `db.open {main?, attach?, readOnly?}` returns a
connection handle (at most 16 per runtime instance; all close when the
runtime restarts) with the declared databases attached under their names;
`SQLITE_LIMIT_ATTACHED` then equals the attached count and `DETACH` is
refused, so SQL cannot reach other files. `db.exec` / `db.query` take an
optional `conn`; `typed: true` returns `{columns, types, rows, cursor?}`
with lossless values (integers, floats with `.` or `e`, `{"b": base64}`
blobs, `{"t": RFC3339}` times) in pages of `pageRows` (default 1000, at
most 10 000, about 4 MiB) continued with `db.next` and no total row cap.
Parameters accept the same typed forms. The Go SDK package
`wasmserver/sqldriver` is a `database/sql` driver (`"dynapp"`) over these
ops. `dynapp-shell-agent hosted import-db <storeId> <name|main> <file>`
copies an existing SQLite file into a stopped server. Full contract:
[contract-db-v2.md](contract-db-v2.md).
SQLite's temporary files (sort spills, temp tables) go to
`hosted-servers/.sqlite-tmp` in the agent state, never the system temp
folder; it is emptied when the agent starts.

### SQL functions (`db.functions`)

A service-mode server can define SQLite scalar functions in its own code.
Declare them on the connection with
`db.open {…, functions: [{name, nArgs, deterministic}]}` and use them in
SELECT lists, WHERE clauses, UPSERTs, triggers and (when deterministic)
indexes.
- Names match `^[a-z_][a-z0-9_]{2,63}$`, with at most 32 per handle.
  Names SQLite already provides are refused.
- The functions exist only on that handle and end when it closes or the
  runtime restarts.
- Each call is a service event of kind `sqlfn` `{name, args}` in the
  `db.v2` typed encoding. The server answers with one value, an error
  fails the statement, and each call has a 30 s deadline. SDKs may ask
  for binary frames instead (`functionWire: "frames1"`; the Go SDK does).
- A function must not use the database.
- Classic servers are refused (`Unavailable`).
- In Go, call `sqldriver.RegisterFunction(name, nArgs, deterministic, fn)`
  from `init`.

Full contract: [contract-db-functions.md](contract-db-functions.md).

## Public HTTP, media folders and host-streamed bodies (0.1.138+)

The wire contract is section 4c of the DynApp repository's
[`docs/hosted-servers.md`](https://github.com/amitbet/dynapp/blob/main/docs/hosted-servers.md).
Everything is generic: any server that speaks a third-party protocol or
serves large files can use it. Capability names for `server.requires`:
`http.public`, `fs.read`, `media.tools`, `media.transcode`, `body.stream`,
`ws` (and `ws.binary`, below; `http.lanConfig` next to the LAN rules;
`fs.wasi` and `fs.watch` are further down). `runtimeInfo` also reports `mediaTools` and `imageDecoder`.

WebSockets work on both listeners: `server.http.websocket` paths upgrade
on the public listener, and `server.websocket` paths on the
serverkit-authenticated one (no `server.http` needed; serverkit's
middleware verifies the DynApp token before the open event). Streamed
`file`/`blob`/`asset`/`transcode` bodies already share one call path
(`serveCallWith`) on both. Browsers reach an authenticated-listener
WebSocket through their agent connection: `servers.websocketOpen/Send/Close`
and `rpc-event` frames, in `shellagent/server_websockets.go` (contract:
the DynApp repository's `docs/mesh-network.md`, section 4).

Where it lives in `shellagent/hosted`:

| Piece | File |
| --- | --- |
| `server.http`, `server.assets`, `server.files`/`server.media` permissions, `paths` config | `manifest_public.go` |
| Public listener (preferred port, stable fallback `publicPort`, per-address LAN sockets from `Options.LANAddresses`), optional DynApp bearer, public request fields | `public.go`, `server.go` (`serveCall`, `jsRequest`) |
| Assets: download/extract with the entry, digests in `install.json`, serving from the zip (stored entries by section, deflated ones by a restartable inflater) | `fetch_assets.go`, `assets.go` |
| `fs.*` with root confinement and symlink resolution | `fsops.go` |
| `image.info` / `image.resize` | `image_ops.go` → `shellagent/imaging` |
| `media.*`, ffmpeg/ffprobe discovery | `media_tools.go` |
| Transcode validation, argument builder, HLS/progressive jobs | `transcode.go` |
| `file`/`blob`/`asset`/`transcode` response bodies | `stream.go` |
| WebSockets (`ws` call kind, `ws.*` ops); `server.websocket` on the serverkit listener | `websocket.go`, `server.go` (`serveAuthenticated`) |

Like other host calls, media and image work pauses the call watchdog, so it
does not count against the 10 s budget; the 3-minute wall clock still
applies. The agent passes LAN addresses only while its own LAN listener is
on (`ListenerMode` `lan`); otherwise the public listener is loopback-only.

`server.http.lan: true` lets the public listener bind the LAN addresses as
well. A package can leave that choice to the owner with
`server.http.lanConfigKey` (capability `http.lanConfig`; list it in
`server.requires` so older agents, which ignore the key and expose the
listener on `lan` alone, refuse the package):

```json
"http": { "lan": true, "lanConfigKey": "shareOnLan" },
"config": [{ "key": "shareOnLan", "type": "boolean", "label": "Share on the local network" }]
```

The key must name a `boolean` config entry whose default is absent or
`false`: the owner turns it on. LAN sockets are bound only while `lan` is
true and that entry is `true` (and the agent's LAN listener is on).
Changing the entry restarts the server, so the listener follows at once.
`lan: true` without a key behaves as before. An update that drops the key
from a package that had one widens exposure and pauses automatic updates;
adding a key does not.

### Safety rules

- Folder access (`paths` config) and `ffmpegPath` come only from the
  owner: packages cannot give them defaults, and `ffmpegPath` must be an
  absolute local path to a regular executable named `ffmpeg` with
  `ffprobe` beside it (`validToolPath`).
- `pathcheck.go` rejects Windows device, UNC (unless a root is UNC),
  alternate-stream and reserved names before any file system access;
  `fsops.go` checks the lexical path against the roots, resolves
  symlinks, and opens through `os.Root`. Reads require regular files and
  open with `O_NONBLOCK` so a FIFO never blocks.
- ffmpeg/ffprobe get the opened file as `/dev/fd/3` (Windows: the path,
  re-checked with `os.SameFile`), `-protocol_whitelist file,pipe` and a
  demuxer allowlist on every input, and a protocol whitelist on every
  output. At most 8 run at once (`mediaProcesses`), as supervised children
  (`proc.ConfigureChild`/`AttachChild`/`KillChild`: process group, Linux
  parent-death signal, Windows kill-on-close job object).
- The public listener admits 16 requests and 64 MiB of bodies at a time,
  allows a DynApp bearer only as the sole Authorization credential, checks
  the WebSocket handshake and origin before the guest, bounds queued
  WebSocket frames by raw size (4 MiB per connection, 32 MiB per server), and closes LAN
  connections when their address is revoked.
- A runtime restart stops transcodes and closes WebSockets.

## Read-only folder mounts and file watching (`fs.wasi`, `fs.watch`)

Contract: [`contract-fs-wasi-watch.md`](contract-fs-wasi-watch.md).

- **Mounts.** For a Wasm server with `server.files`, `wasm_sandbox.go`
  (`startLocked`) applies `hostAPI.wasiFSConfig`, which mounts each
  existing root at `guestMountPath(root.Path)` (the host path in slash
  form; Windows `C:\Photos` → `/c/Photos`, UNC under `/unc`). The mount
  is `rootFS` in `wasi_mounts.go`: an `experimental/sys.FS` that opens an
  `os.Root` at the root's real path for every operation, refuses every
  write with `EROFS`, applies `validateNamespace` to every name on Windows
  and opens only regular files and folders. `fs.roots` adds `guestPath`.
  `SetConfig` restarts a running server, so mounts follow the folder list.
  Isolated workers (parallel reads, isolated jobs) get the same mounts.
- **Watching.** `server.files` `"watch": true` (`Permission.Watch`; adding
  it fails `Spec.covers`). `watch.go` holds the hub (coalescing, the 4096
  path cap and per-root overflow), the `fs.watch` op (`hostAPI.watchNext`)
  and the `onFsChange` loop, started from `server.go` `startLocked` and
  stopped by the server's work context. Native watchers:
  `watch_darwin.go` (FSEvents through purego, so `CGO_ENABLED=0` builds
  work: one stream per server on a private dispatch queue),
  `watch_linux.go` (inotify, a watch per folder, new folders added and
  their entries reported), `watch_windows.go` (recursive overlapped
  `ReadDirectoryChangesW`, cancelled on stop). Event decoding for every
  platform is in `watch_parse.go` without build tags, so it is tested
  everywhere. `fs.watch` is in `RuntimeInfo` only where a native watcher
  exists (`watchSupported`).
- **One consumer.** `Spec.watchByHook` decides: call mode delivers through
  the `onFsChange` hook and `fs.watch` answers `Unavailable`; service mode
  (`"service": true`) must return false there so the guest long-polls
  `fs.watch` instead and no hook loop starts.

## Writable mounts: `server.disk` and `server.files` `"write"` (`disk.v1`, `fs.write`)

Contract: [`contract-fs-write.md`](contract-fs-write.md).

- **Manifest.** `server.disk` (`PermDisk`, `quotaMB` 1–65536, default
  1024; Wasm runtime only) and `server.files` `"write": true`
  (`Permission.Write`). Adding either, or raising the disk quota, fails
  `Spec.covers`, so automatic updates pause.
- **Mounts.** `hostAPI.guestMounts` (`wasi_write.go`) feeds
  `wasiMounts` (`wasm_config.go`), so the per-call runtime, parallel read
  workers, isolated jobs and the service runtime all get the same list:
  `data/disk` at `/data` (read-write, quota) and the roots (read-write
  with `"write": true`). A root whose guest path is exactly `/data` is not
  mounted when the server has `server.disk`. Both use `rootFS` with
  `write` set: every path through `os.Root`, `..` past the mount refused
  (never clamped), the Windows namespace refusals, only regular files and
  folders, `Link`/`Symlink` refused (`ENOTSUP`), `Chmod` accepted and
  ignored. Files in the private folder are created 0600, folders 0700.
- **Quota.** `diskQuota` lives on the top-level `hostAPI` (workers share
  it through `parent`). It is measured once per server start
  (`diskUsage`: regular file sizes plus 512 bytes per file and folder)
  and updated by each create, write, truncate, mkdir, remove and
  replacing rename, which run under its mutex and measure the file before
  and after, so concurrent runtimes stay exact. `disk.usage` returns
  `{usedBytes, quotaBytes}`.
- **ENOSPC.** wazero's `experimental/sys.Errno` has no ENOSPC (unknown
  errnos become EIO), so `wasi_nospace.go` marks the goroutine on a quota
  failure and a function listener on the WASI calls that can grow a mount
  (`fd_write`, `fd_pwrite`, `path_open`, `fd_filestat_set_size`,
  `fd_allocate`, `path_create_directory`) rewrites that call's EIO to
  WASI ENOSPC. `instantiateWASI` installs it for both runtimes.
  `TestDiskQuotaENOSPC` guards the behaviour across wazero upgrades.
- **Streaming.** A `file` response may carry `guestPath` instead of
  `path`; `openGuestFile` picks the mount with the longest matching guest
  prefix (whole path segments) and opens through its `rootFS`. When both
  are set, `guestPath` wins.
- **Snapshots** skip `data/disk` (caches and working files up to 64 GB
  would bloat every archive; data a server must keep belongs in its
  databases or blobs). `Restore` and `recoverSwap` carry the folder over
  the data swap (`keepDisk`).

## Real-time servers: ticks, binary WebSockets, memory

The wire contract is section 4d of the DynApp repository's
`docs/hosted-servers.md`. Capability names for `server.requires`:
`server.tick`, `ws.binary` (binary frames and `ws.sendMany`).

```json
"server": { "runtime": "wasm", "entry": "server.wasm", "memoryMB": 512, "tick": { "hz": 30 },
  "websocket": ["/play"], "requires": ["server.tick", "ws.binary", "ws"] }
```

**Ticks** (`tick.go`). With `server.tick {hz}` (1–60), a goroutine on the
server's `backgroundWork` calls `s.call("hook", {name:"onTick",
ctx:{storeId, now, dtMs, tick}})` from a `time.Ticker`. It shares the
serialized call path and the per-call budget with requests; a timeout or
trap restarts the runtime as usual. A tick that arrives a whole interval
late (the ticker keeps one buffered while a call runs) is dropped, and
the log reports dropped ticks and tick errors at most every 10 s. A
`{pause:true}` reply parks the loop on a wake channel that `s.call`
signals after every `handle` and `ws` call and after a runtime restart;
wakes that arrived before the tick that paused are drained first. The
loop ends with `host.work.ctx` on stop and starts again with the server.
A JS server without `server.onTick`, a Go server without `Server.Tick`
and a Rust server that keeps the default `on_tick` pause on their first
tick.

**Binary WebSocket frames** (`websocket.go`). Incoming binary frames reach
the guest as `{event:"message", connId, binary:<base64>}`. `ws.send`
accepts `{connId, bytes}` instead of `text`; a `ws` reply (open included)
may carry `sendBinary:[base64]`, queued after `send`. `ws.sendMany
{connIds (≤64), text|bytes}` validates the frame once, queues it to each
connection and returns the ids that could not take it (closed, unknown,
over budget) instead of failing. Queue entries carry the frame kind, and
the per-connection (4 MiB) and per-server (32 MiB) budgets count raw
bytes. Both listeners share `serveWebSocket`, so both get this. The
browser relay (`shellagent/server_websockets.go`) already carried binary
frames as `base64`, and the PWA Shell's `appShell.servers.websocket`
sends `ArrayBuffer`/typed arrays and delivers binary messages as
`ArrayBuffer`.

**Memory** (`manifest_realtime.go`, `sandbox.go`). `server.memoryMB`
(128–1024, default 128) sets wazero's memory-limit pages for a Wasm server
and the QuickJS `MemoryLimit` for a JS server. Raising it in an update
fails `covers`, so automatic updates pause for review.

### Image resizing and TurboJPEG

`shellagent/imaging` is a reusable package (`imaging.Resize`,
`imaging.Info`). The pure-Go path always works: it checks the pixel limit
from the header, refuses a working set over 256 MiB, runs two decodes at
a time, decodes JPEG/PNG/GIF/WebP/BMP, scales with CatmullRom
before applying EXIF orientation, composites alpha over white for JPEG,
and falls back from WebP output to JPEG. For JPEG sources it uses
libjpeg-turbo through purego (no cgo) when `libturbojpeg.dylib`,
`libturbojpeg.so` or `turbojpeg.dll` sits beside the agent executable; it
never loads one from `PATH` or the working directory. It picks the
smallest DCT scale at least as large as the target, then does the final
resize and encodes with `tjCompress2`. CMYK/YCCK, any warning other than
"Invalid SOS parameters for sequential JPEG", a working set over 192 MiB,
or any other failure fall back to Go. A 12 MP JPEG to 480×360 takes about
277 ms in Go and 12.5 ms with TurboJPEG on an Apple-silicon Mac
(`go test -bench . ./shellagent/imaging`; the TurboJPEG tests and
benchmark use a Homebrew or `DYNAPP_TURBOJPEG` copy and skip without one).
Release packages do not bundle the library yet.

### Parallel Wasm reads

A Wasm server can return `parallelGet` in its check response (Go SDK
`Server.ParallelGET`). Declare up to 32 case-sensitive paths, for example
`/Items/*/Images/*`. Each star matches one nonempty segment of the decoded
path. Only GET and HEAD qualify. Other methods and paths stay on the main
runtime. Older agents ignore the declaration.

Up to three reusable workers per server run these handlers with
`ctx.isolated` set. Each has its own globals, watchdog, memory limit and
SQLite connection. Workers share compiled code, committed data, permissions
and blob quota. They run module initialization but no install or startup
hooks. Read current access rules from shared storage and keep session state
and mutations on the main runtime. A failed worker is discarded independently.

## Hard links, moves between folders, free space (`fs.links`, `fs.space`)

Contract: [`contract-fs-write.md`](contract-fs-write.md). `mount_ops.go`
handles `fs.link`, `fs.rename` and `fs.space`. Both ends are resolved through
the guest mounts (`guestPathMount`), the parent folders are opened through
`os.Root`, and the call itself works on those open folders and base names, so
a folder swapped for a symlink cannot redirect it. `/data` is refused because
a second name for an outside file would escape its quota.

## Owner-configured network origins (`net.ownerOrigins`)

The app-facing contract is [contract-net-http.md](contract-net-http.md).
`server.net` may add `configKeys` (1–8) naming `string` config fields
without a default; `connect` may then be empty. Implementation
(`shellagent/hosted/net_owner.go`):

- `parseNetPermission` validates `connect`/`configKeys`;
  `Spec.validateNetConfigKeys` (after `server.config` is parsed) requires
  each key to be a `string` field and rejects a non-empty default.
  `Spec.covers` pauses automatic updates when an update adds a key.
- `hostAPI.netPatterns` returns `connect` plus the owner origins, reading
  the config on every call, so `net.request`, `net.download` and redirect
  checks see changes without a restart. Invalid or empty values are
  skipped and logged once per value.
- An owner `https://` URL is a normal connect prefix. An owner `http://`
  URL needs a private host (loopback, RFC 1918, CGNAT, link-local or ULA
  literal; single-label or `.local`/`.lan`/`.home.arpa`/`.internal` name).
- `hostAPI.netClient` uses a scheme-splitting transport: https uses the
  configured `NetClient` transport unchanged; http uses a clone without a
  proxy whose dialer resolves the name, dials only private addresses and
  re-checks the connected address in `net.Dialer.Control` (DNS rebinding
  guard, every hop). The state is per install and goroutine-safe.
- Tests (`net_owner_test.go`) cover the manifest rules, the allow/deny
  matrix, redirects, config changes without restart and the rebinding guard
  (through the `ownerNet.lookup` resolver hook).

The Go SDK `net/http` adapter (`wasmserver.HTTPTransport`,
`HTTPHandler`, `ServeFile`, `ServeBlob`, `ContextFrom`) is described in the
same contract and in [wasmserver/README.md](../wasmserver/README.md).

## Owner settings panels

Include `settings.v1` in `server.requires` to set `settingsPanel: true` on the installed entry.
The owner-only `hostedServers.settingsPanel` RPC takes `storeId`, `instanceId` and an optional
`submission` object. The agent sends GET or POST /DynApp/Settings directly to the running
guest with `ctx.api === "dynapp:settings"`, no user and no public connection. Reject
requests missing this context. The colon is outside the server API ID alphabet.
The caller cannot choose a URL, role or user. A POST contains the submitted JSON (up
to 256 KiB). Return 204 on success or a short, safe 400 message. Validate all fields
and actions in the guest. Never log or return passwords.

GET returns a JSON object with a panels array. For example:

```json
{"panels":[{"id":"jobs","title":"Background jobs","forms":[{"action":"schedule","submit":"Save schedule","fields":[{"name":"hour","type":"number","label":"Hour","min":0,"max":23,"value":3}]}]}]}
```

The RPC wraps the response as {panel, instanceId, addresses}. Addresses are the actual
bound public listener sockets. For a panel with a dashboard path, open
`/.dynapp/open/<instanceId>?path=<encoded-root-relative-path>` on a listed socket.
The listener checks the instance before redirecting to a same-origin page.
