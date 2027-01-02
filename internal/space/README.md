# internal/space

The objects of one space: the header that makes it, the commits, the state they add up to, and snapshots.

| File | What it holds |
|---|---|
| `store.go` | `ID` (a space's prefix, keys and full names) and the names of commits, snapshots and versions |
| `create.go` | the header `space`: reading it, and making a space once |
| `commit.go` | `Commit`: upload, write the next number, take over when another writer had it |
| `migrate.go` | `Begin`: the first commit of a space, from version 1 of a template or from none; `Migrate`: a later version in one commit; `Whole`: is a space that was begun finished |
| `load.go` | `Spaces`, the state from a snapshot and the log, the states held in memory |
| `snapshot.go` | the form of a snapshot, `WriteSnapshot` |
| `orphan.go` | `RemoveOrphans`: bytes that no commit names |
| `retain.go` | `Retain`: old versions and old trash go; one copy at a time |
| `compact.go` | `SnapshotIfDue`; `Compact`: old snapshots and commits go |
| `remove.go` | `Remains` and `RemoveSpace`: the rest of a deleted space; `Next`: one space after the other; `Lease`: one copy for one space |
| `area.go`, `area.lua` | the area of plain objects beside the files: put, read, delete, and the sum that bounds it |
| `area_parts.go` | uploads in parts: begin, a part, complete, end, and reading over the borders of the parts |
| `area_age.go` | the rules of age, and the removal of what they end, of uploads nobody completed and of parts nobody names |
| `area_names.go` | the stored name of an object of the area |
| `area_list.go` | the list of the area in the order of the keys |
| `lock.go`, `unlock.lua` | the lock of a space, for a store without conditional writes |

## Use

```go
id, err := space.NewID(tenant, userOrSharedSpaceID)
header, err := creator.Create(ctx, id) // makes the space if it is not there
```

`objects.Get(ctx, id.Key(name))` reads an object; `id.Object(name)` is the name its encryption is bound to.

```go
spaces := &space.Spaces{...}            // one for each copy of a service
sp := spaces.Space(id, header)
state, err := sp.State(ctx)             // do not change it
number, results, err := sp.Commit(ctx, "user", []space.Change{change}, space.Idempotent(key))
```

`Commits` reads the log for the change feed and `Hint` the cached head. `access.go` writes and lists the access records, streams the bytes of a version or a range of them, and removes the objects of purged files. Only `internal/who` (and the index service) opens a space.

Options of `Commit`: `Idempotent`; `IdempotentAs` for bytes that are not the same twice, with `Repeated` to ask first; `While`, what has to hold for the state that the commit follows; `InCollections`; `TakingAway`, for a commit that says what is gone and has to go into a full space.

## Depends on

`internal/domain`, `internal/seal` and `odin/pkg`.

## Rules

- A file under a `.vec/` folder is changed only with `InCollections`, which `internal/data` and `internal/index` alone pass.
- A note is held in memory up to 4 MiB while it is uploaded and read once; no other body is held.
- A restore of an old version of a note reads that body again, once, so that the commit says what it says. A body that cannot be read, or is not the recorded one, ends the restore.
- A name holds ids and numbers, never a path.
- A space's key is used only when it was read from the header.
- The bytes of a version are stored before a commit names them.
- Uploaded bytes are removed by a writer only when its commit cannot come to be.
- A purge and the retention delete an object only after the commit that no longer names it.
- `internal/index` calls `Retain`, `SnapshotIfDue`, `Compact` and `RemoveSpace`, with the earliest time of three clocks.
- A space that has its header is never removed. An old snapshot or commit goes only after the first snapshot that stays was compared with what came before it (else `ErrDiffers`). That a removal was begun is seen in the store: the first commits are gone, and so is every older snapshot.
- Beside each removal of an object stands, in a line that begins `// Proof:`, what gives the right to it. A test looks for the line.
- A key is made only for a space that has nothing. Else its key was lost: `ErrNotOpened`, and nothing is written.
- A lease saves work and guards nothing. What guards a space is the number of the commit and `While`.
- A commit that is missing or does not read stops the space. A snapshot that does not read is passed over.
- The cached head number never decides that a state is up to date.
- A writer starts no write of its commit 30 minutes after its first upload; orphans are removed after an hour.
- A space follows one template, and takes its versions one after another. `Commit` refuses any other.
- A header that is there and does not read is never written over.
- With an object store that does not honour conditional writes, a space is made only under the space's lock. The lock must end the holder's writing before another can take it.

## Test

```sh
go test -race ./internal/space          # prints the seed of the fault tests; MUNINN_SEED=<n> repeats the faults
go test -count=1 -tags=integration ./internal/space   # needs the development stack
```
