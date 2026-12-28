# internal/data

The routes of the service `data`. Tables (`sql/query`, `sql/exec`, `sql/schema` and `sql/create`), collections of vectors (`collections`), the search (`search`) and the memory (`memory`).

| File | What it does |
|---|---|
| `routes.go` | every route and its rule |
| `sql.go` | the handlers of tables, and the references that `_ref` columns state |
| `collections.go` | the handlers of collections: finding one, writing a segment again until it fits, removing one of many files |
| `search.go` | the search: which files may be in the answer, the words, the meaning |
| `memory.go` | the items of the memory, each a note |
| `items.go` | decodes items, vectors and tags, and holds them to their bounds |
| `body.go` | reads a body, counted, also before its Idempotency-Key is looked up, and decodes it with its values counted |
| `room.go` | shares out the memory of the process among statements and callers |

## Use

`(&data.Handlers{Gate: gate, QueryTime: ..., ExecTime: ..., TableBytes: ..., MemoryBytes: ..., MaxItems: ..., Embed: ...}).Routes(router)`.

## Depends on

`internal/who`, `internal/space`, `internal/sqlbox`, `internal/vec`, `internal/search`, `internal/embed`, `internal/notes`, `internal/show`, `internal/domain` and `odin/pkg`.

## Rules

- An `Idempotency-Key` goes into the commit of its change. No table keeps it: a write to a space needs no leader of rqlite.
- A handler reaches a space only through the gate, and a table only through `internal/sqlbox`.
- Access first, then `room.enter`, a place for the body before a byte of it is read, the file it names, `place.take`, and only then the rest of the body and the file. The file is overwritten before the answer is sent.
- The access record says that a table was queried, never the statement.
- A segment is written with `space.While`: the collection is there and is the one that the write was decided from. Else all of it begins again.
- What the index says is held against the state of the space: a hit is only a live file that the search is about. The reader of a search opens the index and no other file.
- A text goes only to the embedding name that the installation has now, and only when the collection was made with it.
- An error about an item says its place and the field, never an id, a tag or a value. A query is not in the access record.
- A `_ref` value that the caller may not read is left out and not told.

## Test

```sh
go test -race ./internal/data      # over fakes, real requests
```

The whole program, SIGTERM and a hard kill among it: `TestSQL_AsAProcess` and `TestCollections_AsAProcess` in `internal/app`. A search that differs from the plain one prints `MUNINN_SEED`, which repeats it.
