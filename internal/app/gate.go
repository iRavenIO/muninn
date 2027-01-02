package app

import (
	"context"
	"encoding/json"
	"time"

	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/ledger"
	"github.com/iRavenIO/muninn/internal/rqstore"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/template"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/version"
)

// defaultLanguage is the setting odin.portal.default_language of Odin, as Odin publishes it. Muninn does not declare
// it, so it reads the entry itself; without one that reads there is none.
func (p *program) defaultLanguage(ctx context.Context) string {
	raw, found, err := p.cache.Get(ctx, cache.Key("odin", "settings", "odin"))
	if err != nil || !found {
		return ""
	}
	var entry struct {
		Values map[string]struct {
			Value json.RawMessage `json:"value"`
		} `json:"values"`
	}
	var language string
	if json.Unmarshal([]byte(raw), &entry) != nil ||
		json.Unmarshal(entry.Values["odin.portal.default_language"].Value, &language) != nil {
		return ""
	}
	return language
}

// lookForHuginn takes over whether the installation has a Huginn, by the published entry odin:install. When the entry
// cannot be read the last answer stays, and before the first one there is none.
func (p *program) lookForHuginn(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, checkEvery)
	defer cancel()
	if on, err := p.install.On(ctx, "huginn"); err == nil {
		p.huginn.Store(on)
	}
}

// embeddingName is the name to call. Without a Huginn there is none, whatever the setting says: no text goes out, and
// the search is by words. Pieces that wait for a vector go on waiting.
func (p *program) embeddingName() string {
	if !p.huginn.Load() {
		return ""
	}
	return p.settings.Text("muninn.embed.name")
}

// embedding is the client of the installation's embedding name. Both settings are read at each use.
func (p *program) embedding() *embed.Client {
	return &embed.Client{BaseURL: p.baseURL, Name: p.embeddingName,
		Key: func(ctx context.Context) ([]byte, error) { return p.settings.Secret(ctx, "muninn.embed.key") }}
}

// gate puts together what decides who may use a space, and gives the keys it holds, which are run by the caller.
func (p *program) gate(users *credential.Verifier) (*who.Gate, *seal.Keys) {
	store := &objects{settings: p.settings, tenant: p.tenant}
	// The services `store` and `s3` stream to callers, who can be slow: they are not held to a number of connections.
	store.bounded = p.limit != 0 && p.service != "store" && p.service != "s3" && !proxied()
	hold := func() time.Duration { return time.Duration(p.settings.Int("muninn.keys.hold_seconds")) * time.Second }
	keys := seal.NewKeys(p.sealer, clock.System{}, hold)
	conditional := func() bool { return p.settings.Bool(objectStore + "conditional_writes") }
	lock := (&space.CacheLock{Cache: p.cache, Clock: clock.System{}}).Take
	mb := func(name string) int64 { return p.settings.Int(name) << 20 }
	tables := rqstore.New(p.db, p.tenant)
	limits := func(shared bool) space.Limits {
		name := "muninn.space.max_mb"
		if shared {
			name = "muninn.shared.max_mb"
		}
		return space.Limits{SpaceBytes: mb(name), FileBytes: mb("muninn.file.max_mb")}
	}
	files := &template.Maker{TableBytes: func() int64 { return mb("muninn.table.max_mb") }, Limits: limits, Clock: clock.System{},
		ExecTime: func() time.Duration { return time.Duration(p.settings.Int("muninn.sql.exec_ms")) * time.Millisecond },
		Learn:    p.embedding().Learn}
	return &who.Gate{
		Ledger: ledger.Ledger{Teller: p.teller, Installation: p.tenant},
		Spaces: &space.Spaces{Objects: store, Cache: p.cache, Queue: p.queue, Keys: keys, Clock: clock.System{},
			Conditional: conditional, Lock: lock, Hold: hold,
			CacheBytes: p.stateMemory,
			Areas:      store, AreaBytes: func() int64 { return mb("muninn.s3.max_mb") },
			Limits: limits},
		Creator: &space.Creator{Objects: store, Keys: keys, Clock: clock.System{}, Conditional: conditional, Lock: lock},
		Users:   users, Consents: tables, Deleted: tables.DeletedUsers(), Orders: tables.Reindex(),
		WriteOld: version.NewForms(p.install).WriteOld,
		Shared:   &who.Kept{From: tables.SharedSpaces(), Cache: p.cache, Clock: clock.System{}},
		Table:    tables.SharedSpaces(), Groups: who.PublishedGroups{Cache: p.cache}, Queue: p.queue, Clock: clock.System{},
		Tenant: p.tenant, BaseURL: p.baseURL, Life: p.life, Templates: tables.Templates(),
		Files: files, Views: tables.Views(), TableSchema: files.Schema, DefaultLanguage: p.defaultLanguage,
		// Before the settings are read the default would stand for what the installation chose, "never" included.
		MembersAccess: func() string {
			if !p.settings.Ready() {
				return ""
			}
			return p.settings.Text("muninn.members.access")
		},
		ConsentHours: func() int64 { return p.settings.Int("muninn.members.consent_hours") },
		CatchUpRate:  func() int64 { return p.settings.Int("muninn.templates.catchup_per_second") },
	}, keys
}
