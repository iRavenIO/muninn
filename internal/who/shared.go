package who

// Shared spaces: who makes, changes and removes them.
// Every change is made in three steps: the cache is told that the space is changing, the row is written, the cache
// is told that it has. A copy that works without the table (Kept) looks at what the cache was told.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/ledger"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/once"
	"github.com/iRavenIO/odin/pkg/queue"
)

const (
	sharedDeleted = "odin.muninn.space.deleted"
	configChanged = "odin.muninn.config.changed"
	sharedKind    = "shared_space"

	maxName, maxDescription, maxGroups = 100, 1000, 1000
	// finishAfter is how long a space without a header is left alone: it may be being made.
	finishAfter = 30 * time.Second
	// missingFor is how long a group must have been missing from the published list before a sweep removes it.
	missingFor = 5 * time.Minute
	// markLife is longer than a copy keeps a row (keptFor).
	markLife = 24 * time.Hour
	changes  = 3 // tries of a change that others change under
)

// SharedTable is the table of shared spaces for who adds, changes and removes them.
type SharedTable interface {
	SharedSpaces
	// Row gives a row in any state, Named the row that has a name.
	Row(ctx context.Context, id string) (domain.SharedRow, bool, error)
	Named(ctx context.Context, name string) (domain.SharedRow, bool, error)
	// Rows gives those that are not deleted and those whose header is still there, by name.
	Rows(ctx context.Context) ([]domain.SharedRow, error)
	// Insert gives domain.ErrNameTaken for a name that is taken.
	Insert(ctx context.Context, row domain.SharedRow) error
	// Update writes the row if it is not deleted and still has the version was; it gives domain.ErrNameTaken too.
	Update(ctx context.Context, row domain.SharedRow, was int64) (bool, error)
	// Finish says that the space has its header, if it is not deleted.
	Finish(ctx context.Context, id string) (bool, error)
	// Remove marks a row deleted and frees its name.
	Remove(ctx context.Context, id string, at time.Time) (bool, error)
	HeaderRemoved(ctx context.Context, id string) error
}

// Groups knows which groups there are. known is false when nothing says it.
type Groups interface {
	Existing(ctx context.Context) (groups map[string]bool, known bool, err error)
}

// PublishedGroups reads the list of groups that Heimdall publishes.
type PublishedGroups struct{ Cache cache.Client }

// Existing implements Groups. A record that is not there, or of another form, says nothing.
func (p PublishedGroups) Existing(ctx context.Context) (map[string]bool, bool, error) {
	value, found, err := p.Cache.Get(ctx, cache.Key("heimdall", "groups"))
	if err != nil {
		return nil, false, errs.New("store_unavailable", map[string]any{"store": "cache"})
	}
	var record struct {
		V      int      `json:"v"`
		Groups []string `json:"groups"`
	}
	if !found || json.Unmarshal([]byte(value), &record) != nil || record.V != 1 || record.Groups == nil {
		return nil, false, nil
	}
	out := map[string]bool{}
	for _, id := range record.Groups {
		out[id] = true
	}
	return out, true, nil
}

// SharedList gives every shared space that is not deleted.
func (g *Gate) SharedList(ctx context.Context) ([]domain.SharedRow, error) {
	rows, err := g.Table.Rows(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(r domain.SharedRow) bool { return r.Deleted }), nil
}

// SharedOne gives one of them.
func (g *Gate) SharedOne(ctx context.Context, id string) (domain.SharedRow, error) {
	row, found, err := g.Table.Row(ctx, id)
	if err == nil && (!found || row.Deleted) {
		err = notVisible()
	}
	if err != nil {
		return domain.SharedRow{}, err
	}
	return row, nil
}

// actorOf is who the audit record names for a change that somebody asked for.
func actorOf(c credential.Caller) queue.Actor {
	if c.Kind == credential.Key {
		return queue.Actor{Kind: "key", ID: c.Key}
	}
	return queue.Actor{Kind: "user", ID: c.User}
}

// muninn is who it names for what Muninn does by itself.
var muninn = queue.Actor{Kind: "internal", ID: "muninn"}

// audit tells of a change of a shared space or of a template: which one and by whom, never what.
func (g *Gate) audit(ctx context.Context, actor queue.Actor, kind, id string) {
	g.tell(ctx, configChanged, actor, id, map[string]any{"kind": kind, "id": id, "by": actor.ID})
}

func markKey(id string) string { return cache.Key("muninn", "shared", id) }

// changing tells the cache that a space is changing, runs write, and tells it that the change is over. A change
// that no copy could be told of is not made.
func (g *Gate) changing(ctx context.Context, id string, write func() error) error {
	if err := g.Spaces.Cache.Set(ctx, markKey(id), "!"+rand.Text(), markLife); err != nil {
		return errs.New("store_unavailable", map[string]any{"store": "cache"})
	}
	err := write()
	// Left as changing, the space is only not vouched for: that is the narrow side.
	if e := g.Spaces.Cache.Set(ctx, markKey(id), rand.Text(), markLife); e != nil {
		logx.Event(ctx, "muninn.shared.mark_not_written", logx.ID(id), logx.ErrorKind("cache"))
	}
	return err
}

// sharing makes a change of who reaches a shared space, between two records of the ledger. row is the space after it.
func (g *Gate) sharing(ctx context.Context, row domain.SharedRow, change string, done *bool, write func() error) error {
	return g.Ledger.Shared(ctx, ledger.Library{ID: row.ID, Everyone: row.Everyone, Read: row.Read, Write: row.Write}, change,
		func() (bool, error) { err := g.changing(ctx, row.ID, write); return *done, err })
}

func invalid(field, reason string, more ...any) error {
	d := map[string]any{"field": field, "reason": reason}
	if len(more) > 0 {
		d["groups"] = more[0]
	}
	return errs.New("invalid_request", d)
}

// beingMade is the answer while another request makes a space of that name. A repeat may finish it, so it is no answer
// to keep for an Idempotency-Key, as a conflict would be.
func beingMade() error { return errs.New("store_unavailable", map[string]any{"reason": "busy"}) }

func taken() error {
	return errs.New("version_conflict", map[string]any{"field": "name", "reason": "taken"})
}

// groupList is a list as it is stored: each group once, sorted.
func groupList(field string, in []string) ([]string, error) {
	out := append([]string{}, in...)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > maxGroups || slices.ContainsFunc(out, func(id string) bool { return !ids.Valid(id, "grp") }) {
		return nil, invalid(field, "not_groups")
	}
	return out, nil
}

// merge applies a request to a row and checks what comes of it.
func (g *Gate) merge(ctx context.Context, row domain.SharedRow, r domain.SharedRequest) (domain.SharedRow, error) {
	if r.Name != nil {
		row.Name = strings.TrimSpace(*r.Name)
		if row.Name == "" || len([]rune(row.Name)) > maxName || strings.ContainsFunc(row.Name, unicode.IsControl) {
			return row, invalid("name", "not_a_name")
		}
	}
	if r.Description != nil {
		if len([]rune(*r.Description)) > maxDescription {
			return row, invalid("description", "too_long")
		}
		row.Description = *r.Description
	}
	var named [2][]string // the groups this request names, to read and to write
	var err error
	if r.Everyone != nil && *r.Everyone {
		if r.Read != nil && len(*r.Read) > 0 {
			return row, invalid("read", "all_users_or_groups")
		}
		row.Everyone, row.Read = true, []string{}
	} else if r.Read != nil {
		if row.Read, err = groupList("read", *r.Read); err != nil {
			return row, err
		}
		row.Everyone, named[0] = false, row.Read
	}
	if r.Write != nil {
		if row.Write, err = groupList("write", *r.Write); err != nil {
			return row, err
		}
		named[1] = row.Write
	}
	if len(named[0])+len(named[1]) > 0 {
		existing, known, err := g.Groups.Existing(ctx)
		if err != nil {
			return row, err
		}
		if !known {
			return row, errs.New("store_unavailable", map[string]any{"store": "cache"})
		}
		for i, field := range []string{"read", "write"} {
			if missing := without(named[i], func(id string) bool { return existing[id] }); len(missing) > 0 {
				return row, invalid(field, "unknown_group", missing)
			}
		}
	}
	// Writing needs reading.
	if !row.Everyone && (r.Read != nil || r.Everyone != nil || r.Write != nil) {
		if outside := without(row.Write, func(id string) bool { return slices.Contains(row.Read, id) }); len(outside) > 0 {
			return row, invalid("write", "not_in_read", outside)
		}
	}
	return row, nil
}

// without gives those of list that drop does not take out.
func without(list []string, drop func(string) bool) []string {
	return slices.DeleteFunc(append([]string{}, list...), drop)
}

// AddShared makes a shared space: the row first, which nobody reaches yet, then the header. A try after one that
// broke between the two finishes it.
func (g *Gate) AddShared(ctx context.Context, c credential.Caller, r domain.SharedRequest) (domain.SharedRow, error) {
	var none domain.SharedRow
	if r.Name == nil {
		return none, invalid("name", "missing")
	}
	if r.Read == nil && r.Everyone == nil {
		return none, invalid("read", "missing")
	}
	if name, ok := once.Found(ctx); ok {
		id, _, _ := strings.Cut(name, "/") // it made the space, or took over the one of another request
		return g.foundShared(ctx, id, actorOf(c))
	}
	now := g.Clock.Now()
	row, err := g.merge(ctx, domain.SharedRow{SharedSpace: domain.SharedSpace{ID: ids.New(domain.SpacePrefix),
		Version: 1, Read: []string{}, Write: []string{}}, CreatedBy: actorOf(c).ID, CreatedAt: now, UpdatedAt: now,
		Making: true}, r)
	if err != nil {
		return none, err
	}
	old, found, err := g.Table.Named(ctx, row.Name)
	if err != nil {
		return none, err
	}
	switch {
	case !found:
		id := ""
		if r.TemplateID != nil {
			// One that is not there and one that is for users are the same to the caller.
			if id = *r.TemplateID; !ids.Valid(id, domain.TemplatePrefix) {
				return none, unknownTemplate()
			}
		}
		from, err := g.start(ctx, domain.ForShared, id)
		if err != nil {
			return none, err
		}
		if from != nil {
			row.TemplateID = from.ID
		} else if id != "" {
			return none, unknownTemplate()
		}
		if err := g.Table.Insert(ctx, row); errors.Is(err, domain.ErrNameTaken) {
			return none, g.takenMeanwhile(ctx, r)
		} else if errors.Is(err, domain.ErrTooMany) {
			return none, errs.New("invalid_request", map[string]any{"reason": "too_many", "max": domain.MaxShared})
		} else if err != nil {
			return none, err
		}
	case !old.Making || old.Deleted, r.TemplateID != nil && *r.TemplateID != old.TemplateID:
		return none, taken()
	case now.Sub(old.UpdatedAt) < finishAfter:
		return none, beingMade()
	default:
		row.ID, row.Version, row.CreatedBy, row.CreatedAt = old.ID, old.Version+1, old.CreatedBy, old.CreatedAt
		row.TemplateID = old.TemplateID // the space may have been begun with it
		var done bool
		if done, err = g.Table.Update(ctx, row, old.Version); err == nil && !done {
			return none, beingMade()
		}
	}
	if errors.Is(err, domain.ErrNameTaken) {
		return none, taken()
	}
	if err != nil {
		return none, err
	}
	if err := g.finishShared(ctx, row, actorOf(c)); err != nil {
		return none, err
	}
	row.Making = false
	g.audit(ctx, actorOf(c), sharedKind, row.ID)
	return row, nil
}

// takenMeanwhile is the answer to a name that another request took after it was looked for. While that one still makes its space, or
// when its row is gone again, a repeat can get the name or finish the space.
func (g *Gate) takenMeanwhile(ctx context.Context, r domain.SharedRequest) error {
	other, found, err := g.Table.Named(ctx, *r.Name)
	switch {
	case err != nil:
		return err
	case !found, other.Making && !other.Deleted && (r.TemplateID == nil || *r.TemplateID == other.TemplateID):
		return beingMade()
	}
	return taken()
}

// foundShared answers with the space that an earlier run of the same request made before it broke off, and finishes it
// if it has no header yet.
func (g *Gate) foundShared(ctx context.Context, id string, actor queue.Actor) (domain.SharedRow, error) {
	row, found, err := g.Table.Row(ctx, id)
	if err != nil {
		return domain.SharedRow{}, err
	}
	if !found || row.Deleted {
		return domain.SharedRow{}, notVisible()
	}
	if row.Making {
		if err := g.finishShared(ctx, row, actor); err != nil {
			return domain.SharedRow{}, err
		}
		row.Making = false
		g.audit(ctx, actor, sharedKind, id)
	}
	return row, nil
}

func unknownTemplate() error { return invalid("template_id", "unknown_template") }

// finishShared gives a space that has a row its header and what its template asks for, and then lets it be reached.
func (g *Gate) finishShared(ctx context.Context, row domain.SharedRow, actor queue.Actor) error {
	id := row.ID
	sid, err := space.NewID(g.Tenant, id)
	if err != nil {
		return err
	}
	if _, err := g.once(ctx, id, func(ctx context.Context) (space.Header, error) { return g.makeShared(ctx, sid, row.TemplateID) }); err != nil {
		return err
	}
	var done bool
	if err := g.sharing(ctx, row, "made", &done, func() (err error) { done, err = g.Table.Finish(ctx, id); return }); err != nil {
		return err
	}
	if !done {
		// It was removed meanwhile.
		if err := g.dropHeader(ctx, id); err != nil {
			return err
		}
		return notVisible()
	}
	g.tell(ctx, spaceCreated, actor, id, map[string]any{"space": id})
	return nil
}

// makeShared makes the space of a row, from the template that the row names: a member chose it, so no other takes its
// place when it fails. Who wants another removes the space and adds it again.
func (g *Gate) makeShared(ctx context.Context, id space.ID, template string) (space.Header, error) {
	var from *space.Template
	if template != "" {
		var err error
		if from, err = g.start(ctx, domain.ForShared, template); err != nil {
			return space.Header{}, err
		}
		if from == nil { // it was marked as used before the row named it
			return space.Header{}, g.notApplied(ctx, domain.ForShared, domain.TemplateRef{ID: template}, errs.New("internal_error"))
		}
	}
	h, err := g.Creator.CreateFrom(ctx, id, from)
	if errors.Is(err, space.ErrNotOpened) {
		row, _, e := g.Table.Row(ctx, id.Owner())
		if e != nil {
			return h, e
		}
		return h, g.notOpened(ctx, id.Owner(), row.Deleted, err)
	}
	if err != nil {
		return h, err
	}
	sp := g.Spaces.Space(id, h)
	whole, err := sp.Whole(ctx, h)
	if err == nil && !whole {
		_, err = g.finish(ctx, sp, domain.ForShared, from)
		h = g.made(ctx, id, h)
	}
	return h, err
}

// ChangeShared changes one.
func (g *Gate) ChangeShared(ctx context.Context, c credential.Caller, id string, r domain.SharedRequest) (domain.SharedRow, error) {
	var none domain.SharedRow
	if r.Version <= 0 {
		return none, invalid("version", "missing")
	}
	if r.TemplateID != nil {
		return none, invalid("template_id", "only_on_making")
	}
	old, err := g.SharedOne(ctx, id)
	if err != nil {
		return none, err
	}
	conflict := errs.New("version_conflict", map[string]any{"version": old.Version})
	if r.Version != old.Version {
		return none, conflict
	}
	row, err := g.merge(ctx, old, r)
	if err != nil {
		return none, err
	}
	row.Version, row.UpdatedAt = old.Version+1, g.Clock.Now()
	var done bool
	write := func() (err error) { done, err = g.Table.Update(ctx, row, old.Version); return }
	if row.Everyone == old.Everyone && slices.Equal(row.Read, old.Read) && slices.Equal(row.Write, old.Write) {
		err = g.changing(ctx, id, write) // only what it is called
	} else {
		err = g.sharing(ctx, row, "changed", &done, write)
	}
	switch {
	case errors.Is(err, domain.ErrNameTaken):
		return none, taken()
	case err != nil:
		return none, err
	case !done:
		return none, conflict
	}
	g.audit(ctx, actorOf(c), sharedKind, id)
	return row, nil
}

// RemoveShared removes one. From the row on nobody reaches it; then its header goes, which makes its content
// unreadable, and the event says so. What is not done here the sweep does. The row stays: the id is not used again.
func (g *Gate) RemoveShared(ctx context.Context, c credential.Caller, id string) error {
	row, found, err := g.Table.Row(ctx, id)
	if err != nil {
		return err
	}
	if !found {
		return notVisible()
	}
	if !row.Deleted {
		var done bool
		now := g.Clock.Now()
		ended := domain.SharedRow{SharedSpace: domain.SharedSpace{ID: id}}
		err := g.sharing(ctx, ended, "ended", &done, func() (err error) { done, err = g.Table.Remove(ctx, id, now); return })
		if err != nil {
			return err
		}
		if done {
			g.audit(ctx, actorOf(c), sharedKind, id)
		}
	}
	if row.HeaderRemoved {
		return nil
	}
	return g.dropHeader(ctx, id)
}

func (g *Gate) dropHeader(ctx context.Context, id string) error {
	if err := g.removeHeader(ctx, id); err != nil {
		return err
	}
	return g.Table.HeaderRemoved(ctx, id)
}

// dropGroup takes a group out of the lists of one space. A list that is empty by it names nobody.
func (g *Gate) dropGroup(ctx context.Context, group, id string) error {
	for range changes {
		row, found, err := g.Table.Row(ctx, id)
		if err != nil || !found || row.Deleted {
			return err
		}
		is := func(v string) bool { return v == group }
		if !slices.ContainsFunc(row.Read, is) && !slices.ContainsFunc(row.Write, is) {
			return nil
		}
		was := row.Version
		row.Read, row.Write = without(row.Read, is), without(row.Write, is)
		row.Version, row.UpdatedAt = was+1, g.Clock.Now()
		var done bool
		if err := g.sharing(ctx, row, "changed", &done, func() (err error) { done, err = g.Table.Update(ctx, row, was); return }); err != nil {
			return err
		}
		if done {
			g.audit(ctx, muninn, sharedKind, id)
			return nil
		}
	}
	return errs.New("version_conflict")
}

// GroupDeleted takes a removed group out of every list. It is safe to repeat.
func (g *Gate) GroupDeleted(ctx context.Context, m queue.Message) error {
	var data struct {
		Group string `json:"group"`
	}
	if err := json.Unmarshal(m.Data, &data); err != nil || data.Group == "" {
		logx.Event(ctx, "muninn.event.not_read", logx.ErrorKind("form"))
		return nil // it would never read better
	}
	if g.Views != nil {
		views, err := g.Views.List(ctx)
		if err != nil {
			return err
		}
		for _, v := range views {
			if err := g.dropViewGroup(ctx, data.Group, v.ID); err != nil {
				return err
			}
		}
	}
	rows, err := g.Table.Rows(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if !r.Deleted {
			if err := g.dropGroup(ctx, data.Group, r.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// attempt is what a sweep remembers of a space that it could not finish.
type attempt struct {
	next time.Time
	wait time.Duration
}

// The wait after the first failure of a shared space, which doubles with each further one, and the most of it.
const (
	firstWait = time.Minute
	mostWait  = time.Hour
)

// due says whether a sweep tries to finish this space now.
func (g *Gate) due(id string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !now.Before(g.failing[id].next)
}

// finished remembers how an attempt ended: after a failure the next one waits twice as long.
func (g *Gate) finished(id string, now time.Time, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err == nil {
		delete(g.failing, id)
		return
	}
	if g.failing == nil {
		g.failing = map[string]attempt{}
	}
	wait := min(max(2*g.failing[id].wait, firstWait), mostWait)
	g.failing[id] = attempt{now.Add(wait), wait}
}

// SweepShared finishes and removes what a crash or a lost event left. A group leaves the lists here only when the
// published list is there and has lacked it in two sweeps at least missingFor apart.
func (g *Gate) SweepShared(ctx context.Context) error {
	rows, err := g.Table.Rows(ctx)
	if err != nil {
		return err
	}
	var errList []error
	now := g.Clock.Now()
	named := map[string][]string{} // a group to the spaces that name it
	for _, r := range rows {
		switch {
		case r.Deleted:
			errList = append(errList, g.dropHeader(ctx, r.ID))
			continue
		case r.Making && now.Sub(r.UpdatedAt) >= finishAfter && g.due(r.ID, now):
			err := g.finishShared(ctx, r, muninn)
			g.finished(r.ID, now, err)
			if err == nil {
				g.audit(ctx, muninn, sharedKind, r.ID)
			}
			errList = append(errList, err)
		}
		for _, group := range slices.Concat(r.Read, r.Write) {
			named[group] = append(named[group], r.ID)
		}
	}
	if g.Views != nil {
		views, err := g.Views.List(ctx)
		errList = append(errList, err)
		for _, v := range views {
			for _, group := range v.Groups {
				named[group] = append(named[group], v.ID)
			}
		}
	}
	existing, known, err := g.Groups.Existing(ctx)
	errList = append(errList, err)
	g.mu.Lock()
	defer g.mu.Unlock()
	missing := map[string]time.Time{}
	for group, spaces := range named {
		if !known || existing[group] {
			continue
		}
		since, seen := g.missing[group]
		if !seen {
			since = now
		}
		missing[group] = since
		if now.Sub(since) < missingFor {
			continue
		}
		for _, id := range spaces {
			if ids.Valid(id, domain.ViewPrefix) {
				errList = append(errList, g.dropViewGroup(ctx, group, id))
				continue
			}
			errList = append(errList, g.dropGroup(ctx, group, id))
		}
	}
	g.missing = missing
	return errors.Join(errList...)
}
