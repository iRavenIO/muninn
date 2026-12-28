# internal/sqlbox

Runs SQL that a stranger wrote on one table file, and lets it reach nothing else. It is the only package that imports the SQLite binding, `github.com/ncruces/go-sqlite3`.

| File | What it does |
|---|---|
| `open.go` | opens and ends a connection, sets its limits, catches a fault inside SQLite |
| `cut.go` | the memory of a connection: stops SQLite from outside when its time is over, and gives the memory back |
| `authorizer.go` | what a statement may do, which functions it may call, and which modules are there |
| `run.go` | one query, or a list of changes in one transaction |
| `check.go` | whether every view, trigger and expression of a file may run, without running one |
| `schema.go` | the tables, columns and indexes, and the values of the `_ref` columns |
| `functions.go` | `instr`, `trim`, `replace`, `like`, `glob` and their like in Go, so that the time ends them |
| `distance.go` | the distances between vectors, for the collections |
| `own.go` | files that Muninn writes itself: filling one, and going over its rows with little memory |
| `memory.go` | a file in memory, in pieces of 64 KB |
| `layer.go` | the files as SQLite sees them: the table, its journal, and files without a name |
| `refusal.go` | why a statement is refused |

## Use

```go
f, err := sqlbox.Load(body, size)       // or New() for an empty one
defer f.Close()                         // overwrites it
ctx, stop := sqlbox.Within(ctx, limit)
defer stop()
db, err := sqlbox.OpenRead(ctx, f)      // or OpenWrite(ctx, f, most), or OpenMaking for a template
defer db.Close()
answer, err := db.Query(ctx, sqlbox.Stmt{SQL: sql, Params: values})
```

For a file of our own: `OpenFill` and `Fill`, then `OpenScan` and `Each`. The bytes of a `Row` are good until the function that got it returns.

## Depends on

The binding, `internal/domain` for the error codes, and `odin/pkg`.

## Rules

- What the authorizer does not name is refused. A new function is added to its list only after its work was measured.
- `OpenMaking` also refuses what does not come out the same each time: the clock, chance, and what counts changes. `Check` is the last thing asked of a connection, since it takes functions away.
- Nothing is written to a disk.
- No error and no log line holds a word of a statement, a name, a value, or what SQLite said.
- After an error a `DB` is closed, and a file that was open for writing is thrown away.
- The binding has a fixed version. Before another one, run every test here, compare the list of functions, and look for calls to the system that write into SQLite's memory: `cut.go` can take that memory away at any moment.
- A function or a file of ours holds no lock while it touches SQLite's memory.

## What a statement may do

What the authorizer does not name is refused.

| When | Allowed |
|---|---|
| A query | reading; the functions in `authorizer.go`; the pragmas `table_info`, `table_list`, `index_list`, `index_info`, `foreign_key_list`, and `user_version` and `data_version` for reading |
| A change, also | `INSERT`, `UPDATE`, `DELETE`; `CREATE` and `DROP` of tables, indexes, views and triggers; `ALTER TABLE`, `REINDEX`, `ANALYZE`; `PRAGMA user_version = n`; FTS5 tables |
| Never | `ATTACH`, `DETACH`, a transaction of the caller's own, `VACUUM`, everything of `temp`, virtual tables other than those of FTS5, table functions other than `json_each`, `json_tree` and those of the allowed pragmas, any other pragma |

Functions that are refused, or replaced by our own:

| Function | What is done | Why |
|---|---|---|
| `instr`, `trim`, `ltrim`, `rtrim`, `replace`, `like`, `glob` | replaced by Go code that looks at the clock | their work is the product of two lengths, and SQLite does not look at the clock inside a function |
| `unhex`, `json_patch`, `jsonb_patch` | refused | the same |
| `snippet`, `highlight` | refused, also as the rank that a file or a search names | 1 MB of text took more than 50 s and 17 s |
| `regexp*`, `decimal*`, `ieee754*`, `uuid*`, `base64`, `generate_series` | refused | they are additions of the binding: other programs could not open a file that uses them |
| `load_extension`, `readfile`, `writefile`, `edit`, `fts3_tokenizer`, `sqlite_*` | refused | they reach out of the file or into SQLite |

No statement ends later than one second after its time. SQLite ends by itself at its next look at the clock; if it has not after 250 ms, it is stopped from outside (`cut.go`).

## Test

```sh
go test ./internal/sqlbox          # also the shapes
go test -race ./internal/sqlbox    # without them
go test -tags=machine ./internal/sqlbox   # also the peak of memory, which depends on the machine
```
