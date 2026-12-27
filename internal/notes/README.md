# internal/notes

Reads what a note says.

| File | What it holds |
|---|---|
| `parse.go` | `Parse`: the links, tags and front matter of a note, and what was past a bound |

## Use

```go
said := notes.Parse(body) // said.Refs, said.Tags, said.Front, said.Unread
```

Only a writer calls it: for a new version, and for an old version of a note that is restored. What it gives stands in the commit; replaying a log never parses a note.

## Depends on

`internal/domain`. No Markdown or YAML library.

## Rules

- The text is hostile: every pass goes forward only, and everything kept has a bound.
- No anchor, alias, tag or block text of YAML is followed.
- Which file a link means is not decided here but in `domain` (`Apply`).

## Test

```sh
go test ./internal/notes
go test -run '^$' -fuzz FuzzParse -fuzztime 30s ./internal/notes
```
