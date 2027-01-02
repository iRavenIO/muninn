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

2026-12-24, Apple M1 Pro, under load from other work. These are measurements, not promises; the large sizes were not measured (`scripts/measure.sh`). `go test -run '^$' -bench . -benchtime 10x ./internal/vec` prints the times again and `go test -tags=machine -v -run 'IsEnough' ./internal/vec ./internal/data ./internal/sqlbox` the memory.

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

Not exercised: Linux, the object store under load. Larger collections are in [Searches at once in a large collection](#searches-at-once-in-a-large-collection).

## Searches at once in a large collection

2026-12-27, GitHub's runner `ubuntu-latest`: 4 processors (AMD EPYC 9V45), 15,983 MB of memory, 3,071 MB of swap, Linux 7.0.0 on x86_64, Go 1.27.5. The numbers hold for this machine only. [The run](https://github.com/iRavenIO/muninn/actions/runs/52184602485), keeps every time of every answered search in the artifact `measured` for 90 days. MB here is 1,048,576 bytes.

| Items | Segments | At once | Searches | Answered | Refused | Half within | 95 of 100 within | Highest memory of `data` |
|---|---|---|---|---|---|---|---|---|
| 10,000 | 2 | 1 | 200 | 200 | 0 | 54 ms | 66 ms | 198 MB |
| 10,000 | 2 | 8 | 200 | 200 | 0 | 339 ms | 430 ms | 931 MB |
| 10,000 | 2 | 32 | 200 | 200 | 0 | 1.33 s | 1.49 s | 1,001 MB |
| 50,000 | 10 | 1 | 200 | 200 | 0 | 211 ms | 227 ms | 368 MB |
| 50,000 | 10 | 8 | 200 | 200 | 0 | 1.64 s | 1.82 s | **1,271 MB** |
| 50,000 | 10 | 32 | 200 | 200 | 0 | 6.50 s | 6.78 s | **1,361 MB** |
| 100,000 | 20 | 1 | 200 | 200 | 0 | 407 ms | 497 ms | 382 MB |
| 100,000 | 20 | 8 | 200 | 200 | 0 | 3.28 s | 3.48 s | **1,370 MB** |
| 100,000 | 20 | 32 | 200 | 175 | 25 | 11.47 s | 11.84 s | **1,367 MB** |

- **Memory passed the limit that was set.** `muninn.sql.cache_mb` was at its default of 1,024 MB. It bounds what the service counts for its statements, not the memory of the process. The four numbers in bold are above it.
- The 25 refused searches got 503 `store_unavailable`, reason `busy`: the service lets a search wait 10 seconds for memory. The times are those of the answered searches alone.
- Every answered search gave the exact 10 nearest.

**One caller alone** may have 4 requests at once. When one user sent 8 or 32 searches together, 4 were answered and the others (4 or 28) got 429 `rate_limited`, at each of the three sizes.

**How it was measured**

- One item is an id, a vector of 1,536 numbers, a text of 500 characters and two tags. The files of 10,000, 50,000 and 100,000 items had 82, 411 and 822 million bytes. The index service had merged them (`muninn.vectors.segment_items` at its default of 5,000).
- The collection lay in a shared space. Each search that ran at the same time was made by another user.
- A search was a `POST .../query` over HTTP for the 10 nearest by `l2`, without a filter. So many clients as "At once" says each sent the next search when the last one was answered or refused, 200 searches in all. Nothing was sent again.
- The service `data` was a new process for each case. It read the description of the collection and answered one search first, which is not counted in the times.
- Memory is `VmHWM` of `/proc/<pid>/status`, read after the last answer: the most the process held since it started.
- The clients, the service and all stores of the development stack ran on the same machine and shared its processors.

`gh workflow run measure.yml` repeats it, once the workflow is on `main`. On Linux with the development stack it is:

```sh
MUNINN_MEASURE_ATONCE=1536:10000,50000,100000 MUNINN_MEASURE_FILE="$PWD/rows.jsonl" \
  go test -count=1 -tags=integration -run '^TestMeasure_AtOnce$' -v -timeout 270m ./internal/app
```

Not measured: other sizes of vectors, searches with a filter or by words, several copies of `data`, writes during the searches, an object store over a network. A limit of memory is in [Searches in a container with a limit of memory](#searches-in-a-container-with-a-limit-of-memory).

## Searches in a container with a limit of memory

2026-12-28, GitHub's runner `ubuntu-latest`, [the run](https://github.com/iRavenIO/muninn/actions/runs/52206269310). The service `data` ran in a cgroup with the limit and without swap. Each case had a new process and a new cgroup and sent 200 searches, as above. "Before" is the code at `9d94cf1`, which did not read the limit. Highest memory is `memory.peak` of the cgroup, so MB here is 1,048,576 bytes. "Half" and "95" are the times within which half and 95 of 100 answered searches came.

| Limit | Items | At once | Before: answered | Before: highest | Before: half, 95 | Now: answered | Now: highest | Now: half, 95 |
|---|---|---|---|---|---|---|---|---|
| 384 MB | 10,000 | 1 | 200 | 204 MB | 70, 83 ms | 200 | 95 MB | 119, 139 ms |
| 384 MB | 10,000 | 8 | **0, ended** | 384 MB | | 200 | 179 MB | 608, 643 ms |
| 384 MB | 50,000 | 1 | 200 | 385 MB | 301, 323 ms | 200 | 97 MB | 575, 597 ms |
| 384 MB | 50,000 | 8 | **0, ended** | 386 MB | | 200 | 182 MB | 3.0, 3.1 s |
| 1,024 MB | 10,000 | 1 | 200 | 217 MB | 55, 66 ms | 200 | 178 MB | 84, 102 ms |
| 1,024 MB | 10,000 | 8 | 200 | 918 MB | 339, 437 ms | 200 | 630 MB | 536, 637 ms |
| 1,024 MB | 50,000 | 1 | 200 | 408 MB | 218, 236 ms | 200 | 180 MB | 407, 449 ms |
| 1,024 MB | 50,000 | 8 | **31, ended** | 1,035 MB | | 200 | 701 MB | 2.7, 3.7 s |

- The service was not ended in any case. The highest value was 701 MB of 1,024 and 182 MB of 384.
- The price is time: the searches took 1.4 to 1.9 times as long as before, where the code before answered at all. Fewer searches run at once and the cache of the state is smaller. The times of the same code also differed by up to a half between two runs, so these factors are rough.
- Before the last shares were set, a run at 1,024 MB with 8 searches at once showed Go holding 633 MB for 187 MB of live data ([run](https://github.com/iRavenIO/muninn/actions/runs/52204773138)). What is left for the garbage collector follows from it.

The service `index` ran in its own cgroup while the collection grew. It was not ended, and left no merge alone.

| Limit | Items | Highest | Merges | Segments | Before: highest |
|---|---|---|---|---|---|
| 384 MB | 10,000 | 105 MB | 2 | 2 | 140 MB |
| 384 MB | 50,000 | 137 MB | 8 | 10 | 158 MB |
| 1,024 MB | 10,000 | 132 MB | 2 | 2 | 109 MB |
| 1,024 MB | 50,000 | 137 MB | 8 | 10 | 161 MB |

**Without a limit** the service does what it did: no share is bounded, the connections and the spare pieces are not held back. The job of the table above ran again on the new code in the same run. Its highest memory of `data` against the table:

| Items | 1 at once | 8 at once | 32 at once |
|---|---|---|---|
| 10,000 | 198, was 198 MB | 1,010, was 931 MB | 1,092, was 1,001 MB |
| 50,000 | 367, was 368 MB | 1,282, was 1,271 MB | 1,357, was 1,361 MB |
| 100,000 | 392, was 382 MB | 1,375, was 1,370 MB | 1,505, was 1,367 MB |

The times of this job cannot be compared with the table: the runner had another processor (Intel Xeon 6975P-C, not AMD EPYC 9V45), and at 100,000 items and 32 at once 123 searches were answered where 175 were.

Not measured: other sizes of vectors, writes of SQL under a limit, an object store over a network or with TLS, cgroup version 1.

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

## The trial of the names in the S3 area of a space

2027-01-01, Go 1.27, a Mac (Apple M1 Pro) while much other work ran on it, and RustFS in a container on the same machine. The program is in `scripts/names`, and [scripts/README.md](../scripts/README.md) says how it is run. S3 lists in the order of the keys, and the store below must not show them. So each part of a key, which is what stands between two slashes, gets a stored name that is the same each time.

- **A:** the part is sealed with AES-SIV, and the key above it is bound into the seal. A list is opened from the names alone.
- **B:** the name is an HMAC of the part alone. The key itself stands sealed in the first line of each object, so a list reads that line of every object below the prefix.
- **C:** as A while there is room, which is a stored part of at most 255 characters in a stored name of at most 600. Else the name is an HMAC of the part and the key above it, and the object is read as in B. Such a name stands behind a sign that no sealed name begins with.

**C is taken.** It lists as fast as A, and it takes long parts too.

| | A | B | C |
|---|---|---|---|
| Longest part of a key | 143 bytes | 1,024 bytes | 1,024 bytes |
| Most parts in a key | 33 | 29 | 31 |
| Stored name of a key of 900 bytes in one part | 1,468 characters, too long for the store | 34 | 35 |

The store took a part of at most 255 characters, and 1,015 characters were the longest whole name in parts of 100 that it took. 69 characters stand before the name of a space.

### 100,000 keys

"Flat" has all keys right below the prefix, "folders" has 100 in each of 1,000 folders. Time and calls are for one answer of at most 1,000 keys, where the line says nothing else. Memory is the most that the program held more than before.

| Case | A | B | C |
|---|---|---|---|
| Flat, first page | 6.4 s, 100 calls, 9 MB | 42.5 s, 100,100 calls, 66 MB | 4.8 s, 100 calls, 10 MB |
| Flat, a page from the middle | 5.3 s, 100 calls, 12 MB | 27.7 s, 100,100 calls, 66 MB | 3.0 s, 100 calls, 10 MB |
| Flat, all keys held at once | 3.0 s, 100 calls, 72 MB | 27.1 s, 100,100 calls, 106 MB | 3.0 s, 100 calls, 60 MB |
| Folders, first page | 0.8 s, 11 calls, 5 MB | 2.7 s, 3,011 calls, 41 MB | 1.5 s, 11 calls, 5 MB |
| Folders, a page from the middle | 0.8 s, 12 calls, 5 MB | 1.6 s, 3,112 calls, 39 MB | 1.1 s, 12 calls, 5 MB |
| Folders, all keys held at once | 10.0 s, 1,001 calls, 68 MB | 33.4 s, 103,001 calls, 116 MB | 12.7 s, 1,001 calls, 69 MB |
| Folders, the folders alone | 0.5 s, 1 call | 0.9 s, 2,001 calls | 0.5 s, 1 call |
| Put if absent, 100 callers for one key | 1 won | 1 won | 1 won |

10,000 flat keys of 900 bytes, which C names as B does: the first page took B 3.9 s and C 6.1 s, each with 10,010 calls.

The other work on the machine moved the times by up to a factor of two: A and C run the same code on the flat keys. The calls do not depend on it.

### What follows

- **A list of a prefix without a slash behind it reads the whole folder**, since the order of the stored names is not that of the keys. 100,000 keys in one folder cost 100 calls and 3 to 5 seconds for every page. An application that has so many makes folders.
- A page holds only its 1,000 keys in memory, so memory does not grow with the folder.
- **A stored name that does not fit is refused** with `KeyTooLongError`. That meets a key of more than about 31 parts.
- The first line of each object has a fixed size of 4,096 bytes, so the size of an object in a list follows from the listing of the store and costs no call. The time and the ETag come from that listing too. Reading the head of each of the 1,000 objects of a page instead took 1,000 calls more.
- The ETag is that of the stored object, in the form with a hyphen, which says in S3 that it is no MD5 of the bytes. An MD5 would have to stand in the head of each object, which a list does not read.

### What the store learns

How many parts a key has, which objects lie in one folder, and the size and time of each object. With A and C also the length of each part. The same part in the same folder has the same name for ever, so whoever watches sees that a key came back. With A and C the same part in another folder has another name; with B it has the same one, which shows more. No part of a key can be read, and a guess cannot be checked without the key of the space.

## An object of 5 GiB through the S3 door

2027-01-02, Go 1.27, a Mac (Apple M1 Pro) while other work ran on it, and RustFS in a container on the same machine. `TestMeasure_FiveGiB` in `internal/s3` puts one object of random bytes in one call, reads it again and compares it. The process is the door, the client and the sum of both.

| | |
|---|---|
| In | 62 s |
| Out | 49 s |
| Memory that the process took from the system | 54 MB |
