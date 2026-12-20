# Contract: read-only folder mounts and file watching

Capabilities `fs.wasi` and `fs.watch` for hosted servers that declare
`server.files`. This text is the app-facing contract; copy it into the
DynApp repository's `docs/hosted-servers.md` when the agent release ships.

## Read-only WASI mounts (`fs.wasi`)

A Wasm server (`"runtime": "wasm"`) with the `server.files` permission
sees every existing folder in the owner's `paths` config entry mounted
read-only in its WASI file system. Ordinary file code works on it with no
host calls:

```go
entries, _ := os.ReadDir(root.GuestPath)
data, _ := os.ReadFile(path.Join(root.GuestPath, "album", "a.jpg"))
filepath.WalkDir(root.GuestPath, visit)
```

- **Where.** `fs.roots` returns `guestPath` for each root. On macOS and
  Linux it equals `path` (the host path). On Windows the drive becomes a
  lower-case top-level folder and UNC shares live under `/unc`:
  `C:\Photos` → `/c/Photos`, `\\nas\media` → `/unc/nas/media`. Go:
  `wasmserver.FS.GuestPath(hostPath)` converts any host path (from
  `fs.list`, a watch batch, …).
- **Read only.** Opening for write, create, truncate or append, and
  `mkdir`, `rename`, `remove`, `link`, `symlink`, `chmod` and `utimes` fail
  with `EROFS` (Go: "read-only file system").
- **Confinement.** Access goes through the agent's `os.Root` at the
  folder's real path: `..` and symlinks cannot leave the folder (`EACCES`).
  A symlink that stays inside works. Directory listings report symlinks as
  symlinks (they are never followed while listing). The Windows rules of
  `fs.*` (no device names, alternate data streams or device paths) apply.
- **Files.** Only regular files and folders open; FIFOs, sockets and
  devices fail with `EACCES`. Inode numbers in directory entries are 0.
- **Following the folder list.** A change to the owner's folder list
  restarts the server, so the mounts always match it. A folder that does
  not exist when the server starts is not mounted.
- The JavaScript runtime has no WASI file system; it keeps using `fs.*`.

## File watching (`fs.watch`)

```json
{ "permission": "server.files", "reason": "…", "configKey": "folders", "watch": true }
```

Adding `"watch": true` in an update pauses automatic updates (the owner
reviews it). Declare `"requires": ["fs.watch"]` to refuse older agents.

The agent watches every existing root recursively with the operating
system's native notifications (macOS FSEvents, Linux inotify, Windows
`ReadDirectoryChangesW`) and coalesces bursts: a batch is ready once the
folders were quiet for about 250 ms, and at most about 1 s after its first
change.

```json
{ "changes": [ { "path": "/Users/me/Photos/a.jpg", "op": "create" } ],
  "overflow": [ "/Users/me/Photos" ] }
```

- `path` is a host path spelled under the configured root (like `fs.*`).
- `op` is `create`, `write`, `remove` or `rename`. Within a batch each
  path appears once (created then written stays `create`; otherwise the
  last op wins). A rename lists the old and the new path, both as
  `rename`; stat them to see which exists. macOS may report a write to a
  file created moments earlier as `create`.
- `overflow` lists roots whose events were lost: more than 4096 distinct
  paths waited for the server, the OS dropped events, or a delivery
  failed. Rescan those roots.
- On Linux each folder takes one inotify watch; when
  `fs.inotify.max_user_watches` runs out the root is reported as overflow
  and the server log says so.

### Delivery

Exactly one path is active per server:

- **Call mode (today's runtime, JavaScript and Wasm):** the agent calls the
  hook `onFsChange(ctx)` with `ctx = {storeId, now, changes, overflow?}`,
  serialized with other calls. Go: `Server.OnFsChange`. If the hook fails,
  the next batch lists every root as overflow. The `fs.watch` op answers
  `Unavailable` in this mode.
- **Service mode (`"service": true`):** the guest long-polls the host op
  `fs.watch {timeoutMs?}`. It completes with the next batch; with
  `timeoutMs` (1 to 600000) it completes with an empty batch after that
  long. No hook is called. Go: `wasmserver.FS.Watch(ctx)` returns a
  channel of batches (it closes when ctx ends or watching stops).

Watching starts and stops with the server and follows changes to the
folder list (the server restarts). A batch not yet delivered when the
server stops is lost; rescan on start.

Errors: `PermissionDenied` without `server.files` or `"watch": true`;
`Unavailable` when this agent cannot watch (the reason is in the server
log) or in call mode; `Cancelled` when the server stops during a poll.
