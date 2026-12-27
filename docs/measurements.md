# Measurements

What was measured while Muninn was built, on one busy machine. The numbers show where the bounds come from. They are not promises.

## The trial of two SQLite bindings

2026-12-23, Go 1.27.5, a Mac (Apple M1 Pro) while other work ran on it. Both hold SQLite 3.55.0. The same program asked both the same questions, in a folder outside the repositories. The file had 20,000 rows, an index, a view, a trigger and an FTS5 table.

- **A:** `github.com/mattn/go-sqlite3` v1.14.55 with `github.com/asg017/sqlite-vec-go-bindings/cgo` v0.1.6. SQLite in C, through cgo.
- **B:** `github.com/ncruces/go-sqlite3` v0.39.0. SQLite translated to Go by a machine, no cgo. Each connection has its own block of memory, and its files are opened by Go code that we can replace.

| Need | A | B |
|---|---|---|
| Authorizer: forbidden statements refused (40 for reading, 31 for writing), allowed ones let through (11 and 19) | all | all |
| Authorizer cannot be registered | no error is given; the statements would run unguarded | an error |
| Deadline of 300 ms: endless recursion, a cross join, an endless sort | stopped by 307 ms | stopped by 324 ms |
| 3,000 random deadlines under 0.3 ms, worst overrun | 9.0 ms; its source calls the stop "still racy" | 2.8 ms |
| One slow call of `instr` / `trim` (see below) | not stopped: 1.1 s / 4.7 s | not stopped: 1.3 s / 7.2 s |
| FTS5 with `unicode61 remove_diacritics 2` and `bm25` | yes | yes, package `ext/fts5` |
| `sqlite-vec` | yes: l2, cosine, l1; no `dot` | no: its binding does not compile with this version |
| Other vector functions | not tried | `ext/vec1` of the SQLite project (l2 squared, cosine), and functions written in Go |
| Nearest 10 of 20,000 vectors of 768 numbers, l2 / cosine | 35 / 37 ms | `vec1` 41 / 44 ms; in Go 47 / 50 ms, `dot` 62 ms |
| Limit of memory | one for the whole process | one for each connection |
| Small queries beside one that takes all the memory it may, temporary data in memory | 10 of 1,698 failed with "out of memory" | 0 of 1,117 failed |
| An endless sort of 5 s | wrote a temporary file in clear text; 805 MB when looked at after about 4 s | refused at our bound of 64 MB, in memory, after 0.3 s |
| 1,800 damaged files, 13 statements each at most | no crash | no crash, no panic |
| What a fault inside SQLite does | can end the process or damage its memory | by its design a panic, which we can catch |
| A file opened from memory, with nothing in a folder | reading: opened, no more tried | written, closed and read again, `integrity_check` ok |
| Size of `muninn` for macOS arm64 (15.0 MB without) | 16.5 MB | 21.7 MB |
| Size for Linux amd64 (15.7 MB without) | not built: needs a C compiler for Linux | 22.6 MB |
| The image | needs a C compiler and a static link; `CGO_ENABLED=0` goes | as it is |
| New modules | 2 | 3, and two of `golang.org/x` one step newer |
| Upkeep | since 2011, last release 2026-12-13, 147 open issues; `sqlite-vec` 270 open issues, its Go module at 0.1.6 of 2024 while `sqlite-vec` is at 0.1.9 | since 2023, last release 2026-12-09, 5 open issues; nearly all by one person; still version 0, so its interface can change |
| Known vulnerabilities (osv.dev, by module name) | none listed | none listed |
| Licence | MIT; `sqlite-vec` Apache 2.0 or MIT | MIT; the translated code MIT-0; SQLite public domain |

What either choice must handle:

1. **One call of a built-in function is not stopped at the deadline.** SQLite looks at the clock between steps, not inside a function. The time of `instr` and `trim` grows with the product of both lengths: 400 KB in 200 KB took a second, 8 MB in 4 MB had not ended after three minutes. `replace`, `ltrim` and `rtrim` are built the same way and were not measured. With B, our own `instr` and `trim` in Go took about 1 ms for the same calls.
2. **FTS5 asks `PRAGMA data_version` itself.** Without it in the authorizer's list a search in an FTS5 table is refused. It tells only a counter.
3. **With B, running out of memory is a panic.** It has to be caught, and that connection thrown away.

The peak memory of B in the endless sort was 259 MB for a bound of 64 MB, because the file layer of the trial copies its buffer to grow it. The real one has to grow in pieces.

Not exercised: Linux, an image, cgo for Linux, many callers at once, damage made on purpose by somebody who knows SQLite, a kill of the process.

## SQL of a stranger under its bounds

2026-12-23, the same Mac, load 20 to 30 from other work. `go test -v ./internal/sqlbox` prints these again.

| What | Bound | Measured |
|---|---|---|
| Peak memory: queries on a file of 57 MB, sorts that spill among them | 121 MB | 100 MB |
| Peak memory: changing every row of that file | 210 MB | 125 MB |
| A query of one row, the opening of the connection included | none | 0.14 ms |
| Memory of the process after 900 queries, of them 300 that ran out of memory and 300 with a mistake | 200 MB more | 0 MB more; 701 MB before connections gave their block back themselves |
| 8 MB looked at with 4 MB in `instr`, `trim`, `ltrim`, `rtrim`, `replace`, `like`, `glob` | 300 ms | ended at most 3 ms late |
| About 90 statements made to be long, deep or wide | 1 s late | the latest 0.3 s late; 2.2 s before the stop from outside |
| `rank` over a file of 30 MB with 64 KB pages, 60 rows of 250,000 hits, 2,001 words in the search | 1 s late | 0.26 s late; 20 s before |
| Connections stopped at a random moment of a read or a write, 6 at once with the garbage collector running, 20 rounds of 1,200 | the process lives | it did; most of them ended by the time |
| A body of 8 MB with 4 million values | 48 MB asked of the heap | 15 MB; 593 MB before. Without access to the space: under 1 MB |

Functions that were allowed at first and are refused now, one call on at most 1 MB: `snippet` more than 50 s, `highlight` 17 s, `json_patch` 35 s, `unhex` with two values more than 2 minutes.

Not exercised: Linux, an image, many callers with large files at once.

## A search over a collection

2026-12-24, Apple M1 Pro, under load from other work. These are measurements, not promises; the large sizes were not measured (`scripts/measure.sh`). `go test -run '^$' -bench . -benchtime 10x ./internal/vec` prints the times again and `go test -v -run 'IsEnough' ./internal/vec ./internal/data ./internal/sqlbox` the memory.

The 10 nearest by `l2`, in segments of 500 items, up to 8 of them at once. The bytes come from memory: fetching from the object store and decrypting come on top. "First" is with nothing kept, so every segment is read twice. The filter keeps a tenth of the items.

| Items | Numbers | Known | First | With a filter |
|---|---|---|---|---|
| 2,000 | 768 | 3.2 ms | 7.1 ms | 4.1 ms |
| 2,000 | 1,536 | 6.8 ms | 10.4 ms | 4.3 ms |
| 10,000 | 768 | 11.7 ms | 14.1 ms | 7.3 ms |
| 10,000 | 1,536 | 20.7 ms | 29.3 ms | 9.3 ms |

| Peak of memory | Counted | Measured |
|---|---|---|
| A search of 10,000 items of 1,536 numbers, 78 MB of files, 8 segments at once | 116 MB | 50 MB |
| An upload of 500 items of 4,096 numbers, a body of 3 MB, beside the body | 30 MB | 19 MB |
| An upload of 500 items with texts of 8 KB, a body of 3 MB, beside the body | 30 MB | 11 MB |

Not exercised: Linux, the object store under load, collections of more than 10,000 items.

## A collection of many small segments, before and after merging

2026-12-24, Apple M1 Pro, under load from other work (load average 18). `go test -count=1 -v -run AsManySegments ./internal/index` prints the times again. 999 uploads of one item with one number; the query answers all 999 items. The objects are encrypted and in memory: an object store adds one request for each segment.

| | Segments | First query | The next |
|---|---|---|---|
| Before | 999 | 1.2 s | 0.61 s |
| After | 1 | 0.07 s | 0.10 s |

The merging took 1.7 s: 12 merges, since one commit replaces at most 99 segments. Not exercised: Linux, large vectors, an object store over a network.

## The size of the search index of 10,000 notes

`MUNINN_MEASURE=1 go test -count=1 -v -run TestIndexSize_On10000Notes ./internal/index`, 24 December 2026, made-up notes of about a page, vectors of 1,536 numbers, stores in memory. Sizes only: the machine was busy, so no time is given.

| | Bytes | Per note |
|---|---|---|
| Text of the notes | 18.9 MB | 1.9 KB |
| Words (`.muninn/search.db`) | 38.0 MB | 3.8 KB |
| Vectors (`.muninn/search.vec/`) | 115.6 MB | 11.6 KB |

- Each change of a note writes the whole file of the words again: at this size 38 MB, once for all changes within a look.
- A file of a space has at most `muninn.file.max_mb` (256 by default). That is reached at about 67,000 such notes; from then on the index stays at its last commit and `muninn.index.behind` is raised.
