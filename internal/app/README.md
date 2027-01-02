# internal/app

Starts a service of Muninn and joins the other parts to real stores.

| File | What it does |
|---|---|
| `app.go` | boot settings, connections, health routes, router, start and drain |
| `gate.go` | puts `who.Gate` together from the settings and the stores |
| `consume.go` | reads events; a message of another installation is left in the queue and told once |
| `shared.go` | the loop of a consumer, and the sweep of shared spaces and deleted users in the service `store` |
| `index.go` | puts the work of the service `index` together from the settings |
| `objects.go` | the object store that the settings name, opened anew after a change |
| `workdir.go` | empties the work folder at start |
| `memory.go` | reads the memory limit of the container and says how it is shared |
| `turn.go` | in a container, lets one of the works of `index` that take much memory run at a time |
| `dial.go` | in a container, holds the connections to the object store to a fixed number and buffer size |
| `roles.go` | which role holds which permission |
| `*_test.go` | unit tests of the work folder, the roles and `openapi.yaml`; integration tests of the whole program |

## Use

`cmd/muninn` calls `app.Run(ctx, "store")`, with one of `app.Services` or `app.Migrate`.

## Depends on

`internal/domain`, `seal`, `space`, `template`, `who`, `rqstore`, `store`, `data`, `index`, `s3`, `vec`, the root package and `odin/pkg`.

## Rules

- The work folder is emptied before any store is asked, so a start that fails also removes what was decrypted.
- A folder that cannot be emptied stops the start.
- A link in the work folder is removed and never followed.
- Until the settings are read, members get no content.
- `open` opens every store with the name of the installation (`ODIN_NAME`), and `odin/pkg` puts the name into each. No other code writes it or opens a store; `TestInstallation_OnePlaceOpensTheStores` fails on one that does.
- `migrate` makes the streams that are everybody's, never those of Saga.
- Without Huginn in the published list of products there is no embedding name, whatever the setting says: search is by words, and what needs a vector answers `embed_unavailable`. While the list cannot be read, the last answer stays.
- `/readyz` needs the settings, the tables, the cache and the queue.
- An integration test removes the consumers that its services made and the messages of its tenant (`leaveNoEvents`). It leaves those that were there before.

## Test

```sh
go test ./internal/app
go test -count=1 -tags=integration ./internal/app   # needs the development stack
```

### Measuring collections

`TestMeasure_Collections` measures the services `data` and `index` over HTTP, on made-up clustered vectors that are the same in every run. In the usual run it does so with 40 items, only to show that it works. This measures all sizes, from the root of the repository and into a new folder outside it:

```sh
mkdir /tmp/collections && sh scripts/measure.sh /tmp/collections
```

- **Time:** 3 to 5 hours alone. This is an estimate: only 2 of its 15 parts have run, in 13 and 63 minutes, at a load average between 17 and 109.
- **Needs:** the development stack for itself all that time, a quiet machine, and about 10 GB of free disk. With other work beside it the times say nothing; the log has the load average before and after each part.
- **Gives:** the tables for [`docs/measurements.md`](../../docs/measurements.md), at the end of `measure.log`, and the raw numbers in `rows.jsonl`. The last line of the log is `exit 0`.
- **One part alone:** `MUNINN_MEASURE=768:1000,10000 MUNINN_MEASURE_FILE=<file> go test -count=1 -v -timeout 180m -tags=integration -run TestMeasure_Collections ./internal/app`. A size may be followed by `@<segment_items>@<cache_mb>`.
- **Do not kill it:** its rows and objects would stay in the stack.
