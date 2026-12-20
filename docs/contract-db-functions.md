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
- **A function must not use the database.** The connection that called it
  is busy until the function returns. Waiting on another connection that
  needs the same lock can deadlock until the 30 s deadline. Compute from
  the arguments only.
- The calls of one statement run one at a time, in the statement's order.
  Each call is a round trip from the host to the guest. On an Apple M1 Pro
  a 1000-row SELECT takes about 10 ms without a function. A trivial Go
  function adds about 70 µs per row, so the same SELECT takes about 80 ms.
  The function's own work comes on top of that (zlib inflate in the guest
  adds about another 100 µs). Prefer an indexed or stored column for scans
  over very large tables.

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
