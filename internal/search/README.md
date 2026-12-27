# internal/search

The search index of a space. It lies in the space, encrypted like every file: the words in `.muninn/search.db`, the vectors in the collection `.muninn/search`.

| File | What it does |
|---|---|
| `pieces.go` | which files are searched, and how one is cut: a note at its headings, a text in windows |
| `words.go` | the tables of the index, and the search by words |
| `hybrid.go` | two lists as one, and the vector of a piece as an item of the collection |
| `keys.go` | the cache entries of the index, and the order to build it anew |

## Depends on

`internal/domain`, `internal/sqlbox`, `internal/vec` and `odin/pkg`.

## Rules

- What a caller asks becomes quoted words: no operator, column or prefix of FTS5 can be reached.
- This package decides no right. A caller gives the files that may be found.

## Test

```sh
go test -race ./internal/search
```
