# internal/s3

The service `s3`: the object calls of S3 on the area of a space. What a caller sees of it is in [docs/s3.md](../../docs/s3.md).

| File | What it does |
|---|---|
| `door.go` | the routes and their rules, what stands before the router, and the form of every error |
| `calls.go` | put, get, delete, and what is about a whole space |
| `parts.go` | the calls of an upload in parts |
| `age.go` | the rules by which objects end |
| `list.go` | the list |
| [`sign`](sign/README.md) | the signature and the body |
| `testdata/clients` | what the real clients do in the test |

## Use

```go
door := &s3.Handlers{Gate: gate, Clock: clock.System{}}
door.Routes(router)
public := door.Front(router.Public())
```

## Depends on

`internal/s3/sign`, `internal/space`, `internal/who` and `odin/pkg`.

## Rules

- `Front` takes the credential out of the signature, and the router then finds the caller as on every other route. The signature is checked behind it, before anything else is done.
- A call, a parameter or a header that asks for what is not there is refused, and never passed over.
- A put is stored only after its last byte was read and every sum and signature agreed. The sealing needs the end of the body to write its last piece, so the object store never gets a whole object before.
- A deadline moves on with each piece of a body in both directions. After a fault it stays, or the server would wait for the rest.

## Test

```sh
go test -race ./internal/s3/...
go test -tags=integration ./internal/s3                                # needs the object store, aws and uv
MUNINN_S3_CLIENTS=all MUNINN_S3_NODE=<folder with @aws-sdk/client-s3> go test -tags=integration -run TestClients ./internal/s3
go test -tags='integration measure' -run FiveGiB -v ./internal/s3      # an object of 5 GiB
```
