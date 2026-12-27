# cmd/muninn

The one program of Muninn.

| Argument | Does |
|---|---|
| `store`, `data`, `index` | runs that service until `SIGTERM` or an interrupt |
| `migrate` | makes the tables and the queue's streams, then ends |
| `version` | prints the release |

## Depends on

`internal/app`.

## Rules

The program ends with status 2 for another argument, 78 when the installed release refuses this one, and 1 for any other failure.

## Test

`go test ./internal/app`, and with `-tags=integration` for the running program.
