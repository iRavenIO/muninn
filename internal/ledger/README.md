# internal/ledger

Tells Vör of what Muninn did. The acts are in the [README of the repository](../../README.md#what-goes-into-the-ledger). `ledgertest` has a ledger for tests, and the record that an event becomes.

Used by `internal/who` (`shared.go`, `deleted.go`). `go test ./internal/who` tests it.
