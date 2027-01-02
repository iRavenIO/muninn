# Muninn

Each user's own data in Odin: files encrypted with a key of the user's space, with versions and references.

Muninn is one part of Odin, a platform for one tenant that gives an application sign-in, a model gateway, traces, and each user's own encrypted data. What Odin does and how to install it is on [odin.iraven.io](https://odin.iraven.io).

The server encrypts and can open a space. This is not end-to-end encryption.

## Status

In use as a part of Odin.

| Part | What works |
|---|---|
| Spaces | one for each user, and shared ones; encrypted objects, a key for each space, limits |
| Files | versions, the trash, commits of several changes, the change feed, the export |
| Notes | links, embeds, tags and front matter; references and backlinks; stated references |
| Tables | SQL on a table file, within bounds of time and memory |
| Collections of vectors | items whose vectors the caller brings or an embedding name makes, and an exact search for the nearest |
| Search | by words, by meaning, or both, in one space |
| Memory | items to remember, recall, change and forget |
| Templates | what a new space starts with; later versions are brought to the spaces that are there |
| Rights | who may do what, the access record, a member's request and the user's answer |
| The S3 door | the object calls of S3 on an area of each space, for tools that speak nothing else ([what it does](docs/s3.md)) |
| In the background | merging, snapshots, removal of old versions, of the trash and of deleted spaces |

Known limits: every search reads the whole index of the space, so many searches of one very large space at once take much memory. On a machine with 4 processors and 16 GB, with 100,000 items of 1,536 numbers and 32 users searching at once, 25 of 200 searches were refused as busy. The process `data` held up to 1,367 MB, more than the 1,024 MB of `muninn.sql.cache_mb` ([`docs/measurements.md`](docs/measurements.md)).

**The memory limit of the container counts too.** At its start a service reads the limit `L` of its cgroup (version 1 or 2). Without one, everything is as the settings say. With one:

| Share | How much | 384 MiB | 1 GiB |
|---|---|---|---|
| The program | fixed | 64 MB | 64 MB |
| Cache of the state | `muninn.state.cache_mb`, at most `L/8` | 48 MB | 128 MB |
| Sockets to the object store | 16 connections with buffers of 256 KB | 16 MB | 16 MB |
| Spare memory of SQLite's files | fixed | 32 MB | 32 MB |
| Room for the garbage collector, in `data` | `L/8` | 48 MB | 128 MB |
| `data`: all statements and searches together | `muninn.sql.cache_mb`, at most what is left | 176 MB | 656 MB |
| `data`: the most for one request, body and work | what is left | 176 MB | 656 MB |
| `index` | all that is left without the room for garbage, whatever `muninn.sql.cache_mb` says | 224 MB | 784 MB |

- A request that needs more than the most for one gets 503 `store_unavailable` with the reason `never_fits`, at once: waiting does not help. One that fits and finds no room in 10 seconds gets the reason `busy`.
- A statement that writes needs 96 MB and twice the table, so in 384 MiB writes to a table above about 39 MB are refused (`muninn.table.max_mb` is 64 by default).
- The soft limit of Go's memory is `L` less the sockets and a tenth, unless `GOMEMLIMIT` is set.
- The services `data` and `index` bound their connections to the object store, except where the environment names a proxy. Then the buffers of the sockets are not bounded.
- A table that is made or changed from a template counts too: 96 MB and twice the table while its step runs, then its file until the version is in the space. In `data` it takes its room like a statement. One that never fits is not run, and the version counts as too large for the space. In `index` a version with tables takes turns with the looks, rebuilds and walks, so that one of them runs at a time, and a step above what is usable is not run.
- So a small container upgrades templates with tables slowly. In `data`, two spaces that hold changed tables do not wait for each other: one of them is refused, is served as it was, and is tried again from a minute later. Measured with 16 spaces and two small tables each: 71 s in 384 MB, 10 s in 1 GB.
- The log says the room at the start (`memory.room`).

## Notes

A note is a `.md` file as Obsidian writes it. Muninn reads its links, tags and front matter once, when it is written, with its own code: no Markdown or YAML library. Past a bound (4 MiB, 1,000 links, 200 tags, 64 KiB of front matter) the file is stored whole and `refs/{file}/out` says in `unread` what was not read.

The vault in `testdata/vault/` and its `expected.json` are written by hand and checked against the rules in [`internal/domain`](internal/domain/README.md), **not against a running Obsidian**. Where Obsidian chooses another file for a name, this test does not show it.

## What it needs

- Go 1.27.
- rqlite, NATS with JetStream, a Valkey or Redis cache, a key service (Vault or OpenBao), an S3 object store.
- The shared module `github.com/iRavenIO/odin`. `go` fetches it.

## Build

```sh
make build              # go build ./... and bin/muninn
go run ./cmd/muninn version
```

The `Dockerfile` makes the container. Its first lines show the command.

## Run

```sh
muninn migrate          # makes the tables, then ends
muninn store            # spaces, files, access and consent
muninn data             # tables, collections, search and memory
muninn index            # merging, snapshots, removal of what is not kept
muninn s3               # the S3 door
```

Each command reads these from the environment. All are needed.

`ODIN_NAME`, `ODIN_BASE_URL`, `ODIN_TENANT_ID`, `ODIN_MUNINN_DB_URL`, `ODIN_CACHE_URL`, `ODIN_QUEUE_URL`, `ODIN_KEYSERVICE_URL`, and either `ODIN_KEYSERVICE_ROLE` or `ODIN_KEYSERVICE_TOKEN_FILE`.

`ODIN_NAME` is the name of the installation: it chooses the keys of the cache and the mount of the key service. The user in `ODIN_QUEUE_URL` chooses the account of the queue. The four services also need `MUNINN_WORK_DIR`.

**The work folder is emptied at every start.** Give each running service a folder of its own, backed by memory, and put nothing else in it. Nothing is written there today: tables are opened in memory. The program refuses the root of the disk and the home folder, and a folder that is not there.

Optional: `ODIN_HTTP_ADDR` (`:8080`), `ODIN_INTERNAL_ADDR` (`:8081`: `/healthz`, `/readyz`, `/metrics`), `ODIN_TRUSTED_PROXIES` (1), `ODIN_LOG_LEVEL=debug`.

Other settings come from Odin's settings, declared in `settings.go`.

## What goes into the ledger

[Vör](https://github.com/iRavenIO/vor) keeps sealed records of who did what. Where it is installed, the service `store` tells it of the acts below, before and after each. Where it is not, Muninn keeps nothing in its place.

| Act | When | What it says |
|---|---|---|
| `library.shared` | a shared space was made or ended, or other groups can read or write it | the space, and who reaches it after the act: everyone, and the groups, at most 64 of each list by id |
| `erased` | the header of a shared space or of a deleted user's space goes, and nothing in the space can be read any more | the space, its kind (`shared` or `own`), and how many objects it had |

- No record holds a name that somebody wrote or anything of a space.
- **What cannot be recorded first is not done**: `503 act_not_recorded`. What the service does by itself, such as the space of a deleted user, is tried again. While Vör is away the records wait on the disk, up to `muninn.ledger.waiting` (100,000).
- A first record without a second means that nobody knows how the act ended.
- A new shared space whose record was refused stays closed until a repeat or the service finishes it.

Each copy of `store` is a sender of its own and needs:

1. a folder of its own that outlives it and that the user of the container can write: `ODIN_VOR_DIR`, or `/var/lib/odin/vor`. It is not the work folder, which is emptied;
2. a key with the scope `vor.send` in a file: `ODIN_VOR_TOKEN_FILE`, or `/var/run/odin/vor.token`;
3. `ODIN_VOR_URL`, when Vör is not reached at `ODIN_BASE_URL`;
4. somebody who approves the sender `muninn` in Vör.

## Test

```sh
make check                                   # format, vet, staticcheck
go test ./...                                # no outside systems
make itest                                   # needs the development stack
```

The integration tests need the development stack of [`odin`](https://github.com/iRavenIO/odin), cloned beside this repository (`../odin/dev/up.sh`). Without it they are skipped, and a skipped test is not a pass. They also skip, with `NOT RUN`, when Muninn's tables are in the stack already. Do not end a test run by force: its cleanup does not run then.

One of them, `TestTheContractsOfSkein`, puts the service behind two contracts of [Skein](https://github.com/iRavenIO/Skein), for SQL and for vectors, through the [drivers for it](https://github.com/iRavenIO/skein-odin/blob/main/docs/data.md). It also needs `uv` and the network. `TestTheStoreOfSkein` does the same for the S3 door and the store of Skein for S3.

## Map

| Path | What it holds |
|---|---|
| [`cmd/muninn`](cmd/muninn/README.md) | the one program |
| [`internal`](internal/README.md) | all the Go code |
| [`migrations`](migrations/README.md) | tables |
| [`scripts`](scripts/README.md) | the check of a release's number, and the measurement of collections |
| [`test/contract`](test/contract/test_service.py) | the contracts of Skein that the service keeps |
| [`docs/s3.md`](docs/s3.md) | the S3 door: how a tool signs in, and what it does not do |
| [`docs/measurements.md`](docs/measurements.md) | what was measured, and how |
| `settings.go` | the settings Muninn declares, and the embedded migrations |
| `openapi.yaml` | every route; a test keeps it equal to the code |
| `forms.txt` | the number of each stored form |
| `Makefile` | `build`, `check`, `test`, `itest`, `openapi` |

## Read next

[`internal`](internal/README.md) for the packages, then [`internal/seal`](internal/seal/README.md) for the form of an encrypted object.

## Licence

Apache License 2.0. See [LICENSE](LICENSE).
