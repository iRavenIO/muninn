# internal/template

Makes the files that the steps of a template ask for, and says before a template is stored whether it can.

| File | What it does |
|---|---|
| `template.go` | `Maker`: `Check` tries every step, `Making` gives what makes the files for one space |
| `queue.go` | whose table is made next |

## Use

```go
m := &template.Maker{ExecTime: execTime, TableBytes: tableBytes, Limits: limits, Clock: clock.System{}}
err := m.Check(ctx, domain.ForUser, steps)   // 400 with the place of the step and a fixed word
file := m.Making(templateID)                 // one for each space: its tables share one time
made, err := file(ctx, step)                 // made.Close() when it was written
```

Only `internal/who` calls it. `space.Begin` and `space.Migrate` write what it makes.

## Depends on

`internal/domain`, `internal/space`, `internal/sqlbox`, `internal/vec` and `odin/pkg`.

## Rules

- Statements run only in `internal/sqlbox`, under the rules a user's statements have, and may use neither the time nor chance.
- All tables of a version together may take 2 seconds when it is stored, and 10 when a space is made from it.
- One table is made at a time in each copy of a service. The turn goes to the template that has had the least time, so a slow one shuts nobody out. Who waits 10 seconds is told `store_unavailable`.
- What `Check` lets through, `Making` can make, unless a setting is lowered: a user whose space is made can do nothing about a bad template.
- No error holds a path, a text or a statement.

## Test

```sh
go test -race ./internal/template
```
