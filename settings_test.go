package muninn

import (
	"testing"

	"github.com/iRavenIO/odin/pkg/settings"
	"github.com/stretchr/testify/require"
)

// The settings, written out here and not read from the code.
func TestSettings_MatchSpec(t *testing.T) {
	n := func(v float64) *float64 { return &v }
	want := map[string]settings.Def{}
	add := func(name, kind string, def any, low, high *float64) {
		want[name] = settings.Def{Name: name, Type: kind, Default: def, Min: low, Max: high, WriteRole: "admin"}
	}
	add("muninn.space.max_mb", "number", 1024, n(1), n(1048576))
	add("muninn.shared.max_mb", "number", 10240, n(1), n(1048576))
	add("muninn.s3.max_mb", "number", 10240, n(1), n(1048576))
	add("muninn.s3.upload_days", "number", 7, n(1), n(90))
	add("muninn.ledger.waiting", "number", 100000, n(1000), n(1000000))
	add("muninn.file.max_mb", "number", 256, n(1), n(5120))
	add("muninn.sql.query_ms", "number", 2000, n(1), nil)
	add("muninn.sql.exec_ms", "number", 10000, n(1), nil)
	add("muninn.table.max_mb", "number", 64, n(1), nil)
	add("muninn.vectors.segment_items", "number", 5000, n(1), nil)
	add("muninn.vectors.max_items", "number", 200000, n(1), nil)
	add("muninn.members.access", "text", "logged", nil, nil)
	add("muninn.members.consent_hours", "number", 24, n(1), n(168))
	add("muninn.keys.hold_seconds", "number", 300, n(30), n(3600))
	add("muninn.state.cache_mb", "number", 512, n(64), n(65536))
	add("muninn.sql.cache_mb", "number", 1024, n(64), n(65536))
	add("muninn.versions.keep_days", "number", 90, n(1), n(3650))
	add("muninn.versions.keep_count", "number", 20, n(1), n(1000))
	add("muninn.trash.days", "number", 30, n(0), n(365))
	add("muninn.embed.name", "text", "", nil, nil)
	add("muninn.embed.key", "secret", nil, nil, nil)
	add("muninn.templates.catchup_per_second", "number", 20, n(1), n(1000))
	access := want["muninn.members.access"]
	access.Allowed = []string{"logged", "consent", "never"}
	want[access.Name] = access

	for _, d := range settings.Resource("object_store") {
		want[d.Name] = d
	}
	require.Equal(t, want, Settings().Defs())
}
