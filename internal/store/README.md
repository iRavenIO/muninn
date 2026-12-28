# internal/store

The routes of the service `store`. Spaces, files, versions, the trash, commits, the routes of access and consent, and those that manage shared spaces and templates.

| File | What it does |
|---|---|
| `routes.go` | every route and its rule |
| `access.go` | the handlers of consent and of the record |
| `files.go` | spaces, the listing, versions, finding a file by id or path |
| `download.go` | the bytes of a file, one range of it, and the headers a browser gets |
| `commits.go` | every write: one file, or several in a multipart body |
| `refs.go` | stated references, and the three routes that answer about references |
| `changes.go` | the feed of commits, and waiting for the next one |
| `export.go` | the whole space as a compressed tar |
| `admin.go` | the shared spaces as the panel manages them |
| `template.go` | the templates as the panel manages them |
| `patient.go` | the write deadline of a long answer |

## Use

`(&store.Handlers{Gate: gate, Stop: stop}).Routes(router)`.

## Depends on

`internal/who`, `internal/domain` and `odin/pkg`.

## Rules

- A handler reaches a space only through the gate.
- A body is streamed both ways. No upload route is `httpx.Idempotent`, which holds a body in memory: the header `Idempotency-Key` goes to the commit. The routes that write a table keep it in `muninn_request_key`.
- A download or an archive that fails after its first byte breaks the connection.
- A waiting request keeps no state and no connection to a store, and ends when the service stops.
- Waits, downloads and archives are counted for each caller, in each copy of the service.
- Every write of a long answer moves the write deadline on (`patient.go`): a caller who takes nothing is broken off.
- A file is never served as a type a browser could run as a page of the platform.
- `openapi.yaml` names every route; a test keeps them equal.

## Test

```sh
go test -race ./internal/store                          # over fakes, real requests
go test -count=1 -tags=integration ./internal/store     # purge and ranges, needs the development stack
```

Consent is also exercised against the whole program in `internal/app` (`TestAccess_ConsentOverHTTP`).
