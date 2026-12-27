# internal/rqstore

Every SQL statement of Muninn, one file per table.

| File | What it does |
|---|---|
| `access_request.go` | a member's request and the consent it becomes; all of a deleted user's go |
| `deleted_user.go` | the users who were deleted, and whether the owner of a space is no more; the removal of such a space once more |
| `shared_space.go` | shared spaces: who may use them, and their making and removing |
| `template.go` | templates and their versions, which one is the default, and that one was used |

## Use

`rqstore.New(db, tenant)` gives a `*Store`, which is the `who.Consents`; `store.SharedSpaces()` is the `who.SharedTable`, `store.Templates()` the `who.Templates`, `store.DeletedUsers()` the `who.DeletedUsers`.

## Depends on

`internal/domain` and `odin/pkg/rq`.

## Rules

- Every statement names the tenant.
- A write sent twice changes nothing.

## Test

The statements run against a real rqlite in `internal/app` (`TestAccess_Statements`, `TestTemplates_Statements`), where the tests that share the tables run one after another.
