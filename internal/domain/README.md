# internal/domain

Types and rules that touch neither a store nor HTTP.

| File | What it holds |
|---|---|
| `errors.go` | Muninn's error codes, registered at start |
| `ids.go` | the prefixes of the ids |
| `commit.go` | the form of a commit and how it is read |
| `state.go` | `State` and `Apply`, the only way a state changes |
| `ref.go` | references, the rules that bind a link to a file, and the indexes they use |
| `path.go` | `CheckPath` |
| `kind.go` | `KindOf`: what a file is |
| `shared.go` | a shared space's row and what is asked of it |
| `deleted.go` | a deleted user whose data still has to go |
| `access.go` | a shared space's lists, consent requests |
| `template.go` | a template, its versions and steps, their bounds and their stored form |

## Use

A package that answers with one of these codes imports this one.

## Depends on

`odin/pkg/errs`, `odin/pkg/ids` and `golang.org/x/text/unicode/norm`.

## Rules

`Apply` reads only the state and the commit, so every copy reaches the same state from the same log. It binds links, within bounds for one commit that every copy reaches at the same link; it never reads a note. A change that would bind an old log differently raises the form of a commit. A commit or snapshot of a newer form is refused.

A step this program does not know, or one that breaks a rule, is refused when it is stored and again when it is read.

The codes, their status and their meaning are in `errors.go`. A code every product shares is not registered here.

## Which file a link means

Names are compared without regard to case, and composed and decomposed letters are one.

1. The target, with `.md` added if it has no ending, equals a path of the space: that file.
2. Else the target relative to the note's folder equals a path: that file.
3. Else the files whose name, with or without its ending, equals the target's last part, and whose path ends with the whole target if the target has folders. Of several: the one in the note's own folder, else the one with the fewest path parts, else the first by the bytes of the path.
4. None: the reference stays open, with the name that was written.

Among files that rank the same, one whose name has the accents as the target writes them goes first. A bound reference is not looked at again. Past the bounds of one commit (`maxFit`, `maxLooks`, `maxWalk`) a link binds by rules 1 and 2 only, or stays open.

## Test

```sh
go test ./internal/domain
```
