package app

import (
	"context"
	"time"

	"github.com/iRavenIO/muninn/internal/index"
	"github.com/iRavenIO/muninn/internal/rqstore"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/clock"
)

// mostMerged is the most bytes that merging puts into one segment: a query reads up to eight of them at once.
const mostMerged = 64 << 20

// worker puts the work of the service `index` together. Every setting is read at each use.
func (p *program) worker() *index.Worker {
	days := func(name string) time.Duration { return time.Duration(p.settings.Int(name)) * 24 * time.Hour }
	mb := func(name string) int64 { return p.settings.Int(name) << 20 }
	table := rqstore.New(p.db, p.tenant)
	w := &index.Worker{Spaces: p.spaces, Tenant: p.tenant, Cache: p.cache, Clock: clock.System{}, Other: index.CacheTime(p.cache),
		StoreTime: index.StoreTime(p.spaces.Objects), Dead: table.Deleted,
		Orders: table.Reindex(), Templates: table.Templates(),
		Again: func(ctx context.Context, owner string) error { return table.RemoveAgain(ctx, owner, time.Now()) },
		Ready: p.settings.Ready,
		Policy: func() space.Policy {
			return space.Policy{KeepFor: days("muninn.versions.keep_days"), KeepCount: int(p.settings.Int("muninn.versions.keep_count")),
				TrashFor: days("muninn.trash.days")}
		},
		UploadsFor: func() time.Duration { return days("muninn.s3.upload_days") },
		Bounds: func() vec.Bounds {
			// The new segment stays well within what a file may be, and a merge within the memory.
			return vec.Bounds{Rows: int(p.settings.Int("muninn.vectors.segment_items")),
				Bytes: min(mostMerged, mb("muninn.file.max_mb")/2, p.indexMemory()/4)}
		},
		Memory: p.indexMemory, Embed: p.embedding()}
	if p.turn != nil {
		w.Turn = p.turn.take
	}
	return w
}
