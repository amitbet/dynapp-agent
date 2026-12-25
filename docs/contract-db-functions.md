# Contract: guest-defined SQL functions (`db.functions`)

A hosted server in service mode can define SQLite scalar functions in its
own code and use them anywhere SQL accepts a function: SELECT lists, WHERE
clauses, `INSERT … ON CONFLICT DO UPDATE`, triggers, and (when
deterministic) indexes and generated columns. SQL written for a native
SQLite driver with user-defined functions then runs unchanged against the
agent's SQLite.

Agents that implement it list `db.functions` in `hostedServers.runtimeInfo`
capabilities. It builds on [`db.v2`](contract-db-v2.md) connection handles
and on service mode (`"service": true`). Put both `"db.v2"` and
`"db.functions"` in `server.requires`.

## Declaring functions

Functions are declared per connection handle, on `db.open`:

```json
{ "main": "catalog", "functions": [
  { "name": "pack_text", "nArgs": 1, "deterministic": true },
  { "name": "unpack_text", "nArgs": 1, "deterministic": true }
] }
```

- `name` matches `^[a-z_][a-z0-9_]{2,63}$`. At most 32 per handle, with
  no duplicate names.
- `nArgs` is the argument count, from 0 to 127, or -1 for any count. SQLite
  refuses a call with the wrong count ("wrong number of arguments").
- `deterministic: true` registers the function with
  `SQLITE_DETERMINISTIC`. Only deterministic functions may appear in
  indexes, generated columns and CHECK constraints.
- A name SQLite already provides (anything in `pragma_function_list`, such
  as `lower`, `json_extract` or `printf`) is refused. Shadowing a built-in
  would change the meaning of other SQL.
- The functions exist only on that handle. Other handles, the default
  connection used by `db.exec` / `db.query` without `conn`, and other
  servers get "no such function". Two servers may declare the same name
  with different implementations; each statement calls the server that
  owns its connection.
- The declarations end when the handle closes (`db.close`) or the runtime
  restarts (every handle closes then).
- A classic (per-call) server cannot declare functions. `db.open` fails
  with code `Unavailable`, because the server is blocked inside the host
  call and SQLite could not call back into it.

## Calls

While a statement runs, each call of a declared function becomes a service
event of kind `sqlfn`:

```json
{ "result": { "id": 41, "kind": "sqlfn", "input": { "name": "unpack_text", "args": [ { "b": "UEsx…" } ] } } }
```

`args` use the `db.v2` typed encoding: integers as JSON integers, floats
with `.` or `e` (±Inf as `±1e999`), text as strings, BLOBs as
`{"b": base64}`, and NULL as `null`. The server answers with
`service.reply` and one value in the same encoding. `{"t": RFC3339}`
becomes text in SQLite's `YYYY-MM-DD HH:MM:SS` form, and `true` / `false`
become 1 / 0. It may not return a list or other objects. An error reply
becomes an SQLite function error, prefixed with the function name, and
fails the statement.

- `sqlfn` events do not count toward the 64 events in flight, so a
  statement issued by a busy server can always call back.
- Each call must be answered within 30 seconds. Otherwise the statement
  fails.
- If the runtime crashes or restarts during a call, the call fails at once
  and so does the statement.
- **A function must be pure: compute from the arguments only, and make
  no host calls.** The connection that called it is busy until the
  function returns, so a database call can deadlock until the 30 s
  deadline; any other host call, or blocking on other goroutines, stalls
  the statement (and, with frames, the guest's event loop). The Go SDK
  fails a host call made inside a function at once with code
  `InvalidState`.
- The agent runs `db.*` operations outside its pool of host workers:
  they wait on their connection (one statement at a time per handle) and
  on the guest's callbacks, and holding a worker meanwhile could starve
  the operations the guest needs. A connectionless `db.*` call waits for
  the default connection without holding a worker either.
- The calls of one statement run one at a time, in the statement's order.
  Each call is a round trip from the host to the guest. On an Apple M1 Pro
  a 1000-row SELECT takes about 10 ms without a function. A trivial Go
  function adds about 12 µs per row, so the same SELECT takes about 22 ms.
  With a 3.5 KB BLOB in and 8 KB of text out, the round trip adds about
  85 µs per row on top of the function's own work. Prefer an indexed or
  stored column for scans over very large tables.

### Binary frames (`functionWire: "frames1"`)

The JSON event above is the portable form. A guest SDK can instead ask
for binary frames with `db.open {…, functionWire: "frames1"}`; the Go SDK
does. Agents that do not know the field ignore it and keep sending JSON
events, so an SDK that asks for frames must still answer `sqlfn`. An
agent refuses a `functionWire` value it does not support.

- Event (the `service.next` result): `0x00`, kind `1`, the event id
  (u64 little-endian), then the name length (u8), the name, the argument
  count (u8), and each argument as a tag (u8) and its value.
- Tags: `0` null, `1` int64 (8 bytes), `2` float64 (8 bytes, IEEE bits),
  `3` text and `4` blob (u32 length, then the bytes). Integers are
  little-endian.
- Reply: host op `service.frame` with the id (u64), then `0` and one
  tagged value, or `1` and a UTF-8 error message.
- Called synchronously (`host_call`), `service.frame` waits briefly (up
  to 200 µs, less after a long gap between frames) for the next queued
  event and returns it (a frame, or a JSON event as
  `service.next` would) instead of `{"result":null}`. A statement calling
  a function per row then costs one host call per row in the guest.

## Go SDK

```go
import (
	"database/sql/driver"

	_ "github.com/amitbet/dynapp-agent/wasmserver/service"
	"github.com/amitbet/dynapp-agent/wasmserver/sqldriver"
)

func init() {
	sqldriver.RegisterFunction("unpack_text", 1, true, func(args []driver.Value) (driver.Value, error) {
		data, _ := args[0].([]byte)
		return decode(data)
	})
}
```

`RegisterFunction(name, nArgs, deterministic, fn)` must be called from
`init`, before the first `sql.Open`. Every connection the `dynapp` driver
opens then declares all registered functions. The service runtime
dispatches `sqlfn` events to them. Arguments arrive as `int64`,
`float64`, `string`, `[]byte` or `nil`. A result may be any value
`database/sql` accepts as a parameter. `RegisterFunction` panics on an
invalid or duplicate name, as `sql.Register` does. A program that also
builds in classic mode still compiles, but opening a connection fails there.
