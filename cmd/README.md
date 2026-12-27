# cmd

The programs of Muninn. There is one.

| Directory | What it is |
|---|---|
| [`muninn`](muninn/README.md) | the program; its first argument chooses the service |

## Use

```sh
go run ./cmd/muninn version
```

## Depends on

`internal/app`. Nothing imports these packages.

## Rules

A service is an argument of `muninn`, not a program of its own.

## Test

The integration tests of `internal/app` build the program and run it.
