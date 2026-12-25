# Contract: database v2 (`db.v2`)

Hosted servers that run SQL code written for `database/sql` and SQLite
(several database files, BLOB columns, transactions, large result sets)
use this contract. It extends `server.store`. Everything here is optional:
`db.exec` and `db.query` without the new fields behave exactly as before.

Agents that implement it list `db.v2` in `hostedServers.runtimeInfo`
capabilities. Put `"db.v2"` in `server.requires` to refuse older agents.

## Named databases

```json
{ "permission": "server.store", "reason": "…", "databases": ["catalog", "curation"] }
```

- At most 8 names, each `^[a-z][a-z0-9_]{0,31}$`. `main`, `temp` and
  `store` are reserved.
- Each name is the file `data/databases/<name>.sqlite` in the server's data
  folder. The classic `data/db.sqlite` remains, and is called `main`.
- Adding a name to an installed server's manifest is a new grant: automatic
  updates pause until the owner approves. Removing a name is not.
- Snapshots (`backup` / `restore`) include every `databases/<name>.sqlite`,
  with the same journal and `PRAGMA quick_check` rules as `db.sqlite`.

## Connection handles

| Op | Arguments | Result |
| --- | --- | --- |
| `db.open` | `{main?, attach?, readOnly?}` | `{conn}` |
| `db.close` | `{conn}` | `null` (closing an unknown handle is not an error) |

- `main` names the connection's main database: a declared name, or `"main"`
  / absent for `db.sqlite`.
- `attach` lists declared names, attached under their own schema names
  (`SELECT … FROM curation.likes`). `"main"` in `attach` attaches
  `db.sqlite` under the schema name `store` (SQLite reserves `main`).
  A name may appear once per connection.
- `readOnly: true` opens the main database and every attachment with
  SQLite's read-only flag (`mode=ro`), and sets `PRAGMA query_only=ON`
  besides. Writes fail with `attempt to write a readonly database`, even
  after SQL turns `query_only` off, and opening the handle changes no
  file (it does not set the journal mode). A declared database that does
  not exist yet is first created empty (in WAL mode). A read-only handle
  reads a WAL database while other handles write it, so a server can
  keep one writer and a pool of readers.
- Every writable connection uses WAL; every connection uses
  `busy_timeout=5000` and `foreign_keys=ON`, like the default connection.
- After attaching, the host lowers `SQLITE_LIMIT_ATTACHED` to the number of
  attached databases, so SQL can never `ATTACH` or `VACUUM INTO` another
  file, and refuses statements containing the keyword `DETACH`. The default
  connection keeps a limit of 0.
- At most 16 open handles per runtime instance (an isolated job or read
  worker has its own 16). Opening a 17th fails with code `LimitExceeded`.
- Handles are not durable. They all close, rolling back open transactions,
  when the runtime stops or restarts; the default connection's open
  transaction rolls back on a restart too. An unknown or closed handle fails
  with code `BadConnection` and the statement did not run, so a client can
  reopen and retry.
- An isolated worker that ends a call with a transaction open on any of its
  handles is rolled back and the call fails, as for the default connection.
- One handle runs one statement at a time. The host serializes concurrent
  calls on a handle (and on the default connection); open more handles for
  parallel reads.

## `db.exec` and `db.query`

`{sql, params?, conn?, typed?, pageRows?}`

- Without `conn` they use the default connection on `db.sqlite`.
- `db.exec` returns `{changes, lastInsertRowid}`. A string may hold several
  statements.
- `db.query` without `typed` returns objects keyed by column, as before: at
  most 10 000 rows, BLOBs as UTF-8 text or base64, times as UTC RFC 3339.

### Parameters

`params` is an array (positional `?`, `?NNN`) or an object (named `:a`,
`@a`, `$a`; a leading sigil in the key is ignored). Values:

| JSON | Binds as |
| --- | --- |
| `null` | NULL |
| `true` / `false` | INTEGER 1 / 0 |
| a number without `.`, `e` or `E` that fits int64 | INTEGER |
| any other number | REAL (`1e999` and `-1e999` are ±Infinity) |
| a string | TEXT |
| `{"b": "<base64>"}` | BLOB (standard base64 with padding) |
| `{"t": "<RFC 3339>"}` | a time, stored as modernc stores `time.Time` (`2006-01-02 15:04:05.999999999-07:00`) |

### Typed results and cursors

`db.query {…, typed: true}` returns

```json
{"columns": ["id", "v"], "types": ["INTEGER", "BLOB"], "rows": [[1, {"b": "AAE="}]], "cursor": 12}
```

- `types` are the declared column types (`""` for expressions).
- Values: `null`; INTEGER as a JSON integer; REAL as a JSON number that
  always contains `.` or `e` (`3.0`, `1e+21`; ±Infinity as `±1e999`, NaN as
  `null`); TEXT as a string; BLOB as `{"b": base64}`; values SQLite's
  driver returns as times (TEXT in a `DATE`, `DATETIME` or `TIMESTAMP`
  column that parses as a time) as `{"t": RFC 3339 with nanoseconds}`.
- A page holds at most `pageRows` rows (default 1000, at most 10 000) and
  stops after the row that takes it past about 4 MiB. When more rows remain
  the result has `cursor`. There is no total row limit.
- `db.next {cursor}` → `{rows, cursor?}`. The cursor is closed when the
  reply has no `cursor`, or on `db.closeCursor {cursor}` (unknown cursors
  are ignored), and when its connection closes. An unknown cursor in
  `db.next` fails with code `BadCursor`.
- At most 64 open cursors per runtime instance (`LimitExceeded`).
- An open cursor holds a read transaction on its connection. Other
  statements on the same connection still run (as with one modernc
  connection in `database/sql`), but finish or close cursors promptly so
  WAL checkpoints can proceed.

### Binary rows (`raw`)

WebAssembly guests spend longer decoding JSON rows than SQLite spends finding
them. `db.query {…, raw: true}` and `db.next {cursor, raw: true}` reply with a
zero byte (which no JSON reply starts with) and a row frame. Errors stay JSON.
Integers are little-endian, and a `str` is a `u32` length and its bytes:

```
u64 cursor                 0 when no rows remain
u32 columns                then name str, declared type str for each
u32 rows                   then the cells, row by row
```

A cell is a tag byte and its value:

| Tag | Value |
| --- | --- |
| 0 | NULL |
| 1 | `i64` |
| 2 | `f64` |
| 3 | text `str` |
| 4 | BLOB `str` |
| 5 | time `str`, RFC 3339 |
| 6, 7 | false, true |

- With `typed: true`, values and paging are those of the JSON form, except
  that text which is not UTF-8 keeps its bytes. Tags 6 and 7 do not occur.
- Without `typed`, values are those of the classic objects: BLOBs and times
  are text (tag 3), columns come sorted by name, and of columns with the same
  name only the last is sent. Types are empty.
- `db.next` frames have 0 columns; the cells follow the first frame's.

The Go SDK (`Query`, `QueryInto`, `sqldriver`) asks for frames itself.
- The call's deadline applies to each page, not to the cursor's life.

## Go: `database/sql` driver

`github.com/amitbet/dynapp-agent/wasmserver/sqldriver` registers driver
`"dynapp"`:

```go
import (
	"database/sql"

	_ "github.com/amitbet/dynapp-agent/wasmserver/sqldriver"
)

catalog, _ := sql.Open("dynapp", "catalog?attach=curation")
reader, _ := sql.Open("dynapp", "catalog?attach=curation&mode=ro")
ai, _ := sql.Open("dynapp", "ai?attach=catalog,curation")
```

- DSN: `main` or a declared name, then `attach=a,b`, `mode=ro`,
  `_pragma=name(value)` (repeatable, run on every new connection;
  `_pragma=query_only(1)` equals `mode=ro`), `_txlock=deferred|immediate|exclusive`
  and `pageRows=N`. Unknown parameters are errors.
- Each `driver.Conn` is one handle; keep `SetMaxOpenConns` within the 16
  handle limit across all pools.
- Transactions are `BEGIN` / `COMMIT` / `ROLLBACK` on the handle. A failed
  `COMMIT` is followed by `ROLLBACK`. `TxOptions.ReadOnly` sets
  `PRAGMA query_only` for the transaction; isolation levels are accepted
  and SQLite stays serializable.
- Parameters: `nil`, `int64`, `float64`, `bool`, `string`, `[]byte`,
  `time.Time`, other types via `database/sql` conversion, and `sql.Named`
  (not mixed with positional ones).
- Scans return `int64`, `float64`, `string`, `[]byte`, `time.Time` or `nil`,
  as modernc does. `ColumnTypes().DatabaseTypeName()` works.
- `Pinger`, `SessionResetter`, `Validator`; a lost handle is
  `driver.ErrBadConn`, so `database/sql` opens a fresh one. A canceled
  context stops before the next host call.

## Importing an existing database

```sh
dynapp-shell-agent [--state-dir DIR] hosted import-db [--replace] <storeId> <name|main> <file>
```

Copies an SQLite file into the server's data folder with `VACUUM INTO`,
checks the copy with `PRAGMA quick_check`, and moves it into place. It
refuses names the installed manifest does not declare, a server that
answers on its loopback port (stop it first), a target with an
uncheckpointed journal, and a target that already has data unless
`--replace` is given.
