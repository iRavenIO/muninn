# internal/vec

Collections of vectors: what their files are, how a segment is made and read, and the search. It opens no space: it is given a state, and a function that opens the bytes of a version.

| File | What it does |
|---|---|
| `collection.go` | `Collection`, the content of `collection.json`; `Folder` and `Segment`, the files of a collection in a state |
| `segment.go` | making a segment; `Set`, a collection that is read; which rows are still there |
| `query.go` | the nearest items, and the items with given tags |
| `merge.go` | which segments to merge, which rows nobody needs, and one segment in the place of several |
| `cache.go` | what is kept between requests: descriptions, and hashes of ids |

## Use

```go
folder := vec.FolderAt(state, path)                      // or Folders(state) for all
set, err := cache.Ready(ctx, space, folder, reader.OpenKept)
set.Width = set.WidthWithin(bytes)                       // take set.Memory(set.Width) first
hits, err := set.Nearest(ctx, vector, k, filter)

file, err := vec.Build(ctx, items, gone)                 // goes to set.Path(len(items), len(gone))
```

`Load` comes before `Count`, `There`, `MatchingNeed`, `Dead` and `Merge`; `Nearest` and `Matching` call it themselves.

## Depends on

`internal/sqlbox`, `internal/domain` and `odin/pkg`.

## Rules

- The number in a segment's name gives the order, and the last word on an id counts.
- A segment is never changed. One that is not what its name says is broken, and nothing of it is believed.
- `Memory`, `Most` and their like are taken as memory before the work: whoever makes the work larger makes them larger.
- Nothing that is kept, logged or told holds an id, a vector, a text or a tag.
- Every goroutine ends before the call returns, and catches its own panic.
- A change of the form raises `Form` and the line `object.muninn.collection` in `forms.txt`.

## Test

```sh
go test ./internal/vec
go test -tags=machine ./internal/vec            # also the peak of memory, which depends on the machine
go test -run '^$' -bench . ./internal/vec       # the figures of docs/measurements.md
```

`internal/data` tests the search against a plain one, and `internal/template` the file it makes.
