# Contract: writable folders (`server.disk`, `server.files` `"write"`)

Capabilities `disk.v1` and `fs.write`, for Wasm servers
(`"runtime": "wasm"`). Copy this text into the DynApp repository's
`docs/hosted-servers.md` when the agent release ships.

## `server.disk`: a private read-write folder (`disk.v1`)

```json
{ "permission": "server.disk", "reason": "Keeps thumbnails and index caches on disk.", "quotaMB": 4096 }
```

- `quotaMB` is 1 to 65536 (default 1024). Adding `server.disk` or raising
  `quotaMB` in an update pauses automatic updates. Wasm runtime only.
- The folder is mounted at `/data` in the module's WASI file system,
  read-write. Ordinary file code works: create (including exclusive
  create), write, append, positioned writes, truncate, sync, `mkdir`,
  rename and remove within `/data`, `rmdir`, and setting times. `chmod`
  succeeds and changes nothing. Symlinks and hard links cannot be created
  (`ENOTSUP`). A rename between `/data` and another mount fails.
- **Quota.** Usage is the size of every file plus 512 bytes for each file
  and folder. It is measured when the server starts and kept current by
  every change, across all of the server's runtimes. A create, write,
  extension or `mkdir` that would pass the quota fails with `ENOSPC`
  ("no space left on device") and writes nothing. Shrinking, overwriting
  in place and removing always work. A file removed or replaced (by a
  rename) while the server still has it open keeps its blocks until its
  last descriptor closes, so it stays charged, growth included, until
  then. Renaming a file onto itself frees nothing. `disk.usage {}` returns
  `{usedBytes, quotaBytes}` (Go: `wasmserver.Disk.Usage()`).
- **Confinement.** `..` past `/data` and symlinks that lead out of it are
  refused for every operation, including a rename's destination.
- **Lifetime.** The folder lives in the server's data folder and survives
  restarts and updates; uninstalling without keeping data removes it.
  **Backups leave it out**: it is for caches and working files that may
  be large, so a snapshot holds only the databases, blobs and assistant
  sessions. A restore keeps the current `/data` contents in place. Keep
  data the server cannot rebuild in its databases or blobs.
- If an owner folder's guest path is exactly `/data`, `/data` is the
  private folder and that owner folder is not mounted (`fs.*` still
  reaches it).

## `server.files` with `"write": true` (`fs.write`)

```json
{ "permission": "server.files", "reason": "Moves duplicates you confirm into a trash folder.", "configKey": "folders", "write": true }
```

- The owner's folders are mounted read-write at their `guestPath` with
  the same write surface as `/data`, and no quota. Adding `"write": true`
  pauses automatic updates. Without it the mounts stay read-only (`EROFS`).
- Every operation stays inside the folder (no `..`, no symlink escapes,
  including a rename's destination), and on Windows the `fs.*` path
  refusals apply (device names, alternate data streams, device paths).
- The `fs.*` host ops stay read-only.

## Streaming a file from a mount

A response's `file` body may name a guest path instead of a host path:

```json
{ "file": { "guestPath": "/data/thumbs/x.jpg", "contentType": "image/jpeg" } }
```

The agent maps the guest path back to the host file through the mount it
falls under (`/data/...` with `server.disk`, or a root's `guestPath`),
with the same confinement, and streams it with Range, conditional
requests and HEAD. Only regular files are served. A path outside every
mount answers 403; a missing file 404; a folder 400.

**Precedence:** when `guestPath` is set (non-empty), it is used and
`path` is ignored. Without it, `path` is a host path under a
`server.files` root, as before (it requires `server.files`).

Go SDK: `FileBody.GuestPath`, and `wasmserver.ServeGuestFile(w, r,
guestPath)` under `HTTPHandler` (`ServeFile` keeps taking a host path).
