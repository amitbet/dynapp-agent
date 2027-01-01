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

## Host writers on `/data`: `media.convert`

`media.convert {…transcode fields, to, maxBytes?}` (capability
`media.convert`, with `server.media` `"transcode": true` and
`server.disk`) has ffmpeg write a complete file to `to`, a path under
`/data` whose folder exists; an existing file there is replaced.

- Before ffmpeg starts, the conversion **reserves** its output cap in the
  quota: `maxBytes` when given, else 4 × the input's size (at least
  64 MiB), or the free space when that is less. Reserved bytes are not
  available to other writes (the server's own, or other conversions)
  until the conversion ends, so concurrent writers cannot pass the quota
  together. `disk.usage` reports only what files use.
- ffmpeg stops at the cap. An output that reaches it fails with code
  `NoSpace`, naming the cap and what set it.
- ffmpeg writes into a staging folder beside the disk folder, on the same
  file system but outside the guest's view, and the finished file is
  moved into place atomically, where its actual size is charged and the
  reservation given back. Every other outcome gives the reservation back
  and deletes the unfinished file; leftovers of an interrupted conversion
  are deleted when the server starts. The staging folder is never part of
  snapshots.
- Go SDK: `wasmserver.Media.Convert(ConvertOptions{…, MaxBytes: n})`.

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

## Hard links, moves and free space (`fs.links`, `fs.space`)

WASI file code cannot link, and cannot rename between two mounts. These host
ops can, for folders granted with `"write": true`:

| Op | Does |
| --- | --- |
| `fs.link {from, to}` | makes `to` a second name for the file `from` |
| `fs.rename {from, to}` | moves a file or folder, also between two owner folders on one drive; replaces an existing file |
| `fs.space {path}` | returns `{totalBytes, freeBytes}` of the drive that holds `path` |

- Paths are guest paths. `from` and `to` may be in different owner folders.
  `/data` is refused by `fs.link` and `fs.rename`, because it has a quota;
  `fs.space` accepts read-only folders too.
- `fs.link` never replaces a file: it fails with `AlreadyExists`. It links
  regular files only.
- Errors: `CrossDevice` (two drives: copy instead), `Unsupported` (the file
  system has no links), `AlreadyExists`, `NotFound`, `PermissionDenied`,
  `InvalidArgument`.
- Go SDK: `wasmserver.FS.Link`, `FS.Rename`, `FS.Space`.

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

**Identity precondition.** The agent opens the path after the handler
returns, so a concurrent writer may have replaced the file the handler
checked. A `file` body (`guestPath` or `path`) may carry `size` and
`modTimeUnixNano` from the handler's own `fstat` of the file it checked;
each is optional. The agent compares them with the file it opens and,
on any difference, answers 503 with `Retry-After: 1` (code
`Unavailable`) instead of serving other content.

```json
{ "file": { "guestPath": "/data/thumbs/x.jpg", "size": 18234, "modTimeUnixNano": 1714979289123456789 } }
```

Go SDK: `FileBody.GuestPath` (and `Size`, `ModTimeUnixNano`), and
`wasmserver.ServeGuestFile(w, r, guestPath)` under `HTTPHandler`
(`ServeFile` keeps taking a host path). `wasmserver.ServeGuestFileChecked(w,
r, guestPath, file)` takes the `*os.File` the handler has open and fills
the precondition from it.
