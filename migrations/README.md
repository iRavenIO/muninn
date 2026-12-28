# migrations

The tables of Muninn in rqlite. `muninn migrate` applies them.

| File | What it makes |
|---|---|
| `0001_init.sql` | shared spaces, templates and their versions, access requests |
| `0002_shared_state.sql` | the column `state` of a shared space |
| `0003_template_used.sql` | the column `used_at` of a template: when a space was first made from it |
| `0004_deleted_user.sql` | the ids of deleted users: whose data still has to go, and that they are gone |
| `0005_view.sql` | the sections of the safe: `muninn_view` |
| `0006_template_versions.sql` | one draft, one waiting and one active version of a template |
| `0007_template_corrects.sql` | which version a version corrects |
| `0008_reindex.sql` | the orders to build the search anew, and what has followed them |
| `0009_request_key.sql` | the `Idempotency-Key`s of the service `store`, with the answers they keep for 24 hours |

## Rules

- Nothing about a space or its files is in a table. A space is in the object store.
- A released file is not edited, not even its comments: the names of documents in some of them (`51-muninn-build.md`) point to papers that are not published. A change is a new, higher-numbered file.
- A release with a new migration raises the minor number.

## Test

```sh
go test -count=1 -tags=integration -run Migrate ./internal/app   # needs the development stack
```
