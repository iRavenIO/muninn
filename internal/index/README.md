# internal/index

The work of the service `index`, off the caller's path: merging collections, writing snapshots, keeping the search index, removing what is no longer kept and what is left of deleted spaces.

| File | What it does |
|---|---|
| `index.go` | `Worker`: one unit of work at a time, the waits after a failure, the counts |
| `follow.go` | `Look`: the spaces that have new commits or were deleted |
| `search.go` | the search index follows the commits: words first |
| `embed.go` | the vectors of the pieces that wait for one |
| `retention.go` | `Walk`: every space once a day |
| `merge.go` | merging the segments of a space, and the rest of removed collections |
| `delete.go` | the objects of a deleted space; a space whose key is lost; the mark of a damaged one |
| `time.go`, `time.lua` | the clocks of the cache's machine and of the object store, and what is told when they are apart |

## Use

```go
w := &index.Worker{Spaces: spaces, Tenant: tenant, ...}   // every field
queue.Consume(..., "odin.muninn.space.changed", w.Changed)
queue.Consume(..., "odin.muninn.space.deleted", w.Deleted)
w.Run(ctx)                                                // returns when nothing of it runs any more
```

`Counts`, `Waiting`, `Damaged` and `Clocks` are the metrics.

## Depends on

`internal/alert`, `internal/domain`, `internal/embed`, `internal/seal`, `internal/search`, `internal/space`, `internal/sqlbox`, `internal/vec` and `odin/pkg`.

## Rules

- A space leaves the waiting set only when its work is done.
- A merge that does not fit in the memory is made of a smaller part of its window, or of any two neighbours that fit. A collection is left alone only when not even two segments fit, and the log says what they need and what there is.
- The commit guards a merge, not the lease: its check asks for exactly the files that were merged.
- Nothing is removed by its age unless three clocks say that it is old: this copy's, the cache's and the object store's.
- A space that has its header, or whose owner is not known to be deleted, is never removed, whatever a message says.
- The daily work of a space begins with the question whether its owner is gone. If so and the header is there, the row is worked again (`Again`): the service `store` removes headers, this one never does.
- A space is marked as damaged by what is in the object store, never by what is missing in the cache. The mark goes with the space.
- Of a space whose snapshot and log do not agree, no snapshot and no commit is removed, and nothing is repaired.
- The pieces that wait for a vector are rows in the space, written in one commit with their words, and go in one commit with their vectors. The cache only says which spaces to look at.
- The commit of the index itself asks for nothing. The old index is removed from the store at once: a purged note may be in it.
- An embedding name that fails or has changed stops only the vectors.
- One space or collection that fails stops no other, and is not tried again at once.
- The key and the state of a space are dropped when the unit ends.
- A log event and a metric hold ids and numbers, never a path, an item or a key.

## Test

```sh
go test -race ./internal/index                              # one test prints its seed
go test -count=1 -tags=integration -run TestDeletedUser ./internal/app   # needs the development stack
```
