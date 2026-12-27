# internal/alert

Tells an administrator of something that people have to look at, once for a time however many copies find it.

| File | What it does |
|---|---|
| `alert.go` | `Teller`: `Raise` publishes `odin.muninn.alert.raised`, `Clear` publishes `odin.muninn.alert.cleared` |

## Use

```go
t := alert.Teller{Cache: cache, Queue: queue, Clock: clock}
told := t.Raise(ctx, "muninn.space.damaged."+space, "critical", alert.Once, map[string]any{"space": space})
t.Clear(ctx, "muninn.space.damaged."+space) // nothing, if it was not raised
```

## Depends on

`odin/pkg`.

## Rules

- The data holds ids and numbers, never a path, a name or a text.
- The cache remembers what was raised. If it is emptied, an alert that lasts is raised once more.

## Test

```sh
go test ./internal/alert
```
