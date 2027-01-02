// Package muninn holds what the product declares at its root: its settings and its migrations.
package muninn

import (
	"embed"

	"github.com/iRavenIO/odin/pkg/settings"
	"github.com/iRavenIO/vor/tell"
)

// Migrations is here because an embedded folder must lie below the file that embeds it.
//
//go:embed migrations/*.sql
var Migrations embed.FS

// Settings declares the settings of Muninn.
func Settings() *settings.Set {
	// A high of 0 means that the specification sets no upper limit.
	number := func(name string, def int, low, high float64) settings.Def {
		d := settings.Def{Name: name, Type: "number", Default: def, Min: &low, WriteRole: "admin"}
		if high > 0 {
			d.Max = &high
		}
		return d
	}
	return settings.Declare("muninn", []settings.Def{
		number("muninn.space.max_mb", 1024, 1, 1048576),
		number("muninn.shared.max_mb", 10240, 1, 1048576),
		number("muninn.s3.max_mb", 10240, 1, 1048576),
		number("muninn.s3.upload_days", 7, 1, 90),
		// How many records may wait for the ledger before an act that needs one is refused.
		number("muninn.ledger.waiting", tell.Most, 1000, 1_000_000),
		number("muninn.file.max_mb", 256, 1, 5120),
		number("muninn.sql.query_ms", 2000, 1, 0),
		number("muninn.sql.exec_ms", 10000, 1, 0),
		number("muninn.table.max_mb", 64, 1, 0),
		number("muninn.vectors.segment_items", 5000, 1, 0),
		number("muninn.vectors.max_items", 200000, 1, 0),
		{Name: "muninn.members.access", Type: "text", Default: "logged", Allowed: []string{"logged", "consent", "never"}, WriteRole: "admin"},
		number("muninn.members.consent_hours", 24, 1, 168),
		number("muninn.keys.hold_seconds", 300, 30, 3600),
		number("muninn.state.cache_mb", 512, 64, 65536),
		// What all statements and searches of one copy may take together. The memory limit of the container counts too:
		// README.md says how it is shared.
		number("muninn.sql.cache_mb", 1024, 64, 65536),
		number("muninn.versions.keep_days", 90, 1, 3650),
		number("muninn.versions.keep_count", 20, 1, 1000),
		number("muninn.trash.days", 30, 0, 365),
		// Empty is unset: no search by meaning and no collection that makes its own vectors.
		{Name: "muninn.embed.name", Type: "text", Default: "", WriteRole: "admin"},
		{Name: "muninn.embed.key", Type: "secret", WriteRole: "admin"},
		number("muninn.templates.catchup_per_second", 20, 1, 1000),
	}).
		// Every space lives in the object store.
		Needs("object_store")
}
