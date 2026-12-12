# Hosted DynApp servers

A hosted server is a Phase 3a DynApp-aware server (see `docs/mesh-network.md`
in the dynapp repository) whose application code is one open JavaScript file
from a Dyner store package. This agent downloads it, runs it in a sandbox and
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

`hosted.ParseSpec` / `hosted.ParsePackage` validate it: a relative `.js`
entry without `..`; 1–8 `provides` (API id regex, `v ≥ 1`); ≤ 8 `apps`;
known permissions with reasons of 20–400 characters, `quotaMB` 1–65536
(default 1024) only on `server.blobs`, `providers` ⊆ {claude, codex} only
on `server.agent`, `connect` (https origins or path prefixes) only on
`server.net`; ≤ 32 config fields with keys `^[a-zA-Z][a-zA-Z0-9_]{0,39}$`
and types `string`, `number`, `boolean`, `enum` (with `values`) or
`secret`.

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
  install.json   {storeId, revisionId, version, manifest, enabled, installedAt, updatedAt, port, instanceId, entrySha256}
  code/<entry>
  data/          dynapp-server-key.pem, db.sqlite, blobs/, assistant/
  config.json    {values:{…}} (0600)
  logs/server.log (JSON lines, rotated at 5 MB, keeps server.log.1 and .2)
```

- The port is picked once from 9100–9199 and kept across updates, restarts
  and an uninstall with `keepData`.
- `update` keeps `data/`, `config.json`, the port and the enabled flag.
- `uninstall` removes `code/` and `install.json`; `keepData: false` removes
  the whole directory.
- `onInstall(ctx)` runs once after an install or update, `onStart(ctx)` on
  every start.
- Enabled installs start with the agent and all servers stop on shutdown.
- Statuses: `installing`, `starting`, `running`, `restarting`, `stopped`,
  `crashed`.

## Sandbox

One QuickJS runtime per server (128 MB), calls serialized. Data crosses the
boundary as JSON through a single Go binding; a prelude builds `host.*` and
`console`. QuickJS's `std`, `os`, `print` and timer globals are removed, and
the runtime's WASI root is a directory that does not exist, so even a
dynamic `import("qjs:std")` sees no files. The entry is evaluated as a
classic script in strict mode.

Each call may use **10 s of JavaScript execution**. Time spent blocked in a
host API (`host.net.request`, a model-backed `host.secrets.scan`) does not
count; a call's wall clock is capped at 3 minutes. A call that runs out is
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
| `host.blobs.put(key, base64, mime?)`, `get`, `delete`, `usage` | `server.blobs` | keys `^[A-Za-z0-9._-]{1,128}$`, quota enforced, 64 MiB per blob |
| `host.secrets.scan(text)`, `host.secrets.redact(text, spans?)` | `server.secrets` | UTF-16 offsets; scanning is pluggable (below) |
| `host.config.get()` | – | defaults applied, secrets included |
| `host.log(level, …args)`, `console.*` | – | to `logs/server.log` and the log ring |
| `host.now()`, `host.uuid()`, `host.randomBase64(n ≤ 1024)` | – | |
| `host.net.request({url, method, headers, body, bodyBase64, timeoutMs})` | `server.net` | URL and every redirect must match `connect`; 16 MiB response; ≤ 60 s |

## HTTP surface

On `127.0.0.1:<port>`:

- `/.well-known/dynapp-server` and `/challenge`: serverkit, no auth.
- `GET /health`: `{ok, name, version, instanceId, features:{dynappServer, hosted, assistant, secretScan}}`.
- `/_mcp/*`: only when `server.agent` is declared and an assistant runtime
  is plugged in; loopback peers only, the assistant checks its per-run token.
- `/v1/assistant/*` (with `server.agent`): authenticated, then the assistant
  handler with the user in `hosted.AssistantIdentityFrom(ctx)`; 501 without
  an assistant runtime.
- Everything else: serverkit `Middleware` (server-scoped token, `api` among
  `provides`), then `server.handle(req, ctx)`.

`req = {method, path, query, headers, body, bodyBase64}` (headers lower-case
without `authorization`/`cookie`; `audio/*`, `image/*`, `video/*`,
`application/octet-stream` and other binary or non-UTF-8 bodies arrive as
`bodyBase64`; 16 MiB limit). `ctx = {user:{sub,email,name,role}, api,
requestId}`. The response is `{status?, headers?, json? | body? |
bodyBase64?}`. A JS exception answers 500 (details in the server log), a
timeout 504.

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
| `logs` | `{storeId, after?, limit?: 200}` | `{entries:[{seq,time,level,message}], next}` |
| `getConfig` | `{storeId}` | `{schema, values (no secrets), secretsSet}` |
| `setConfig` | `{storeId, values}` (`null` resets a key) | same; a running server restarts |
| `status` | `{storeId}` | entry + `{memoryBytes, requests, errors, assistant:{active}}` |

`entry = {storeId, name, version, revisionId, instanceId, port, status,
enabled, startedAt, lastError, provides, icon}`. Log sequence numbers start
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
`server.assistant.tools` and runs them in the sandbox with `ctx.user`; when
the server declares `server.secrets`, every string in a tool result is
passed through the scanner's redaction before it is returned.
