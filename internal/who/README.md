# internal/who

Decides who may do what with a space, keeps the access record and the consents.

| File | What it does |
|---|---|
| `resolve.go` | the one decision, the list of spaces a caller may reach, and the `Reader` and `Writer` it gives out |
| `elsewhere.go` | a file of another space that a reference goes to, for one caller |
| `record.go` | the access record, written and listed |
| `consent.go` | a member's request, the user's yes, no and end |
| `shared.go` | making, changing and removing shared spaces; a removed group; the sweep; the published list of groups |
| `kept.go` | the rows of shared spaces for the time the table does not answer |
| `template.go` | what a new space starts from; making, changing and deleting templates |
| `making.go` | how a space that is begun is finished: one making at a time, and what happens when its template fails |
| `deleted.go` | a deleted user: written down first, then the space is closed and the requests and consents go, tried again until it is done; whether a caller was deleted; a space whose key is lost |
| `whotest/` | the tables of shared spaces, of templates and of deleted users, and the list of groups, for tests |

## Use

```go
a, err := gate.Resolve(ctx, caller, "me", true)        // or a usr_ or spc_ id; false: numbers only
r, err := a.Read(ctx, who.Opening{Route: r.Pattern, File: id})
w, err := a.Write()
```

## Depends on

`internal/alert`, `internal/domain`, `internal/space` and `odin/pkg`.

## Rules

- A route never opens a space itself; a test fails if it does.
- What the caller may not see and what is not there get one answer, and nothing more is logged.
- A member never writes a user's space, and gets no content before the record is stored.
- A run reaches the space of its own user, with the scope `muninn.user`, and no other. Only the S3 door lets a run in.
- An opening with `Query: "collection"` gives a member the descriptions of the collections, or, when it names one of these files, the folder of that collection and nothing else.
- A consent is kept in rqlite only. What cannot be known is a no.
- Only the user's own first use makes their space. One that was begun and not finished looks to all others as if it were not there; the owner's next use finishes it, from the default template of that moment.
- A header is removed only when the table says that the owner is gone (`removeHeader` asks it). A missing record, an error or a suspension proves nothing.
- A user who has a row in the table of deleted users is refused before anything is written. That one has none is remembered for 5 seconds (`livingFor`), and not at all when a space is made.
- A making goes on when its caller goes away, and ends with its time or with `Gate.Life`. After that, `Gate.Wait` returns when the last one is over.
- A template is marked as used before anything names it. From then on it is never deleted.
- A template that cannot be applied is counted and told to the log and in an alert: its id, its version and the code, never what it holds.
- A signed-in user has a group only if the token and the published user record both name it.
- A shared space's row is read at each decision. Every change of a row tells the cache before and after.
- A group list that is emptied names nobody, never all users.

## Test

```sh
go test -race ./internal/who
go test -count=1 -tags=integration ./internal/who   # needs the development stack
```
