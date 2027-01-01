# scripts

Checks that are run at a release, and two measurements.

| File | What it does |
|---|---|
| `measure.sh` | Measures collections of every size, for hours: see [`internal/app`](../internal/app/README.md) |
| `names/` | The trial of the names of objects in the S3 area of a space: three ways, one table |
| `check-release.sh` | Refuses a tag whose number does not say what the release does to stored forms |
| `check_release_test.go` | Tests the script on repositories it makes |

## Use

```sh
scripts/check-release.sh 0.2.1
```

The build runs it before anything else. If the tag does not exist yet, the present commit is checked. The status is 0 when it passes, 1 when it refuses and 2 for a tag that does not have the form `1.2.3`. A leading `v` is refused.

The trial of the names needs the object store of the development stack and nothing else of it. With 100,000 keys it takes up to an hour, most of it for writing and removing, and it removes what it wrote. Without `MUNINN_NAMES` it takes 1,000 keys, and half a minute. `MUNINN_NAMES_ONLY=A-flat,C-folders` measures only these.

```sh
MUNINN_NAMES=100000 go test -count=1 -timeout 120m -tags=names -v ./scripts/names
```

## Depends on

`bash`, `git`, the folder `migrations/` and the file `forms.txt`.

## Rules

- A migration that was in a release never changes and is never removed. A new one is added.
- A patch release adds no migration and changes no line of `forms.txt`. Such a change needs a higher minor number.
- `check-release.sh` and its test are the same as in the other products.
- `migrations/released.txt` holds the checksum of every released migration. Before a tag, `scripts/check-release.sh --record` adds the new ones; it refuses when an old one has changed. Commit the file.

## Test

```sh
go test ./scripts
```
