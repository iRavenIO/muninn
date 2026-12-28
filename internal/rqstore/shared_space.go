package rqstore

import (
	"context"
	"encoding/json"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/rq"
)

// SharedSpaces is the table of shared spaces.
type SharedSpaces struct{ s *Store }

// SharedSpaces gives that table.
func (s *Store) SharedSpaces() SharedSpaces { return SharedSpaces{s} }

// most is how many shared spaces a listing reads: no more are made.
const most = domain.MaxShared

const (
	allUsers      = `"all_users"`
	sharedColumns = `id, name, description, read, write, created_by, created_at, updated_at, deleted_at, version, state, template_id`
	// usable is a row that somebody may reach.
	usable = `deleted_at IS NULL AND state = 'ready'`
)

func scanShared(from row) (domain.SharedRow, error) {
	var r domain.SharedRow
	var read, write, state string
	var created, updated int64
	var deleted *int64
	var template *string
	if err := from.Scan(&r.ID, &r.Name, &r.Description, &read, &write, &r.CreatedBy, &created, &updated, &deleted,
		&r.Version, &state, &template); err != nil {
		return domain.SharedRow{}, err
	}
	if template != nil {
		r.TemplateID = *template
	}
	r.Everyone, r.Read, r.Write = read == allUsers, groups(read), groups(write)
	r.CreatedAt, r.UpdatedAt = time.UnixMilli(created).UTC(), time.UnixMilli(updated).UTC()
	r.Deleted, r.Making, r.HeaderRemoved = deleted != nil, state == "making", state == "removed"
	return r, nil
}

// rows reads at weak: the node that leads answers, or nobody does.
func (t SharedSpaces) rows(ctx context.Context, where string, args ...any) ([]domain.SharedRow, error) {
	got, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: "SELECT " + sharedColumns +
		" FROM muninn_shared_space WHERE tenant_id = ? AND " + where, Args: append([]any{t.s.tenant}, args...)})
	if err != nil {
		return nil, err
	}
	var out []domain.SharedRow
	for got.Next() {
		r, err := scanShared(got)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (t SharedSpaces) one(ctx context.Context, where string, args ...any) (domain.SharedRow, bool, error) {
	got, err := t.rows(ctx, where, args...)
	if err != nil || len(got) == 0 {
		return domain.SharedRow{}, false, err
	}
	return got[0], true, nil
}

// Get reads what decides who may use a shared space; one that is deleted or still being made is not found. A list
// that does not read names nobody.
func (t SharedSpaces) Get(ctx context.Context, id string) (domain.SharedSpace, bool, error) {
	r, found, err := t.one(ctx, "id = ? AND "+usable, id)
	return r.SharedSpace, found, err
}

// List gives every shared space that somebody may reach, by name.
func (t SharedSpaces) List(ctx context.Context) ([]domain.SharedSpace, error) {
	got, err := t.rows(ctx, usable+" ORDER BY name LIMIT ?", most)
	var out []domain.SharedSpace
	for _, r := range got {
		out = append(out, r.SharedSpace)
	}
	return out, err
}

// Row gives a row in any state.
func (t SharedSpaces) Row(ctx context.Context, id string) (domain.SharedRow, bool, error) {
	return t.one(ctx, "id = ?", id)
}

// Named gives the row that has the name.
func (t SharedSpaces) Named(ctx context.Context, name string) (domain.SharedRow, bool, error) {
	return t.one(ctx, "name = ?", name)
}

// Rows gives those that are not deleted and those whose header is still there, by name.
func (t SharedSpaces) Rows(ctx context.Context) ([]domain.SharedRow, error) {
	// Those that are deleted and done stay for ever: they are left out of the limit's way.
	return t.rows(ctx, "(deleted_at IS NULL OR state <> 'removed') ORDER BY name LIMIT ?", most)
}

func encode(r domain.SharedRow) (read, write string) {
	list := func(l []string) string {
		b, _ := json.Marshal(append([]string{}, l...)) // strings always encode
		return string(b)
	}
	if r.Everyone {
		return allUsers, list(r.Write)
	}
	return list(r.Read), list(r.Write)
}

func taken(err error) error {
	if rq.IsConstraint(err) {
		return domain.ErrNameTaken
	}
	return err
}

// Insert keeps a new row. With most that are not removed it is domain.ErrTooMany.
func (t SharedSpaces) Insert(ctx context.Context, r domain.SharedRow) error {
	read, write := encode(r)
	state := "ready"
	if r.Making {
		state = "making"
	}
	var template any
	if r.TemplateID != "" {
		template = r.TemplateID
	}
	// Counted in the statement that writes, so that two at once do not both take the last place.
	got, err := t.s.make(ctx, r.ID, rq.Stmt{SQL: `SELECT 1 FROM muninn_shared_space WHERE id = ?`, Args: []any{r.ID}},
		rq.Stmt{SQL: `INSERT INTO muninn_shared_space
		(id, name, description, read, write, template_id, created_by, version, state, tenant_id, created_at, updated_at)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM muninn_shared_space WHERE id = ?)
			AND (SELECT count(*) FROM muninn_shared_space
				WHERE tenant_id = ? AND (deleted_at IS NULL OR state <> 'removed')) < ?`,
			Args: []any{r.ID, r.Name, r.Description, read, write, template, r.CreatedBy, r.Version, state, t.s.tenant,
				r.CreatedAt.UnixMilli(), r.UpdatedAt.UnixMilli(), r.ID, t.s.tenant, most}})
	if err != nil || got[0].RowsAffected == 1 {
		return taken(err)
	}
	// Nothing written: there is no place, or a statement that was sent twice finds its own work.
	if _, found, err := t.Row(ctx, r.ID); err != nil || found {
		return err
	}
	return domain.ErrTooMany
}

// Update writes the row if it is not deleted and still has the version was. The state is not its to change. The
// Idempotency-Key of a request that finishes the space of another one is tied to it as well: several keys can name one
// space, each with an ending of its own.
func (t SharedSpaces) Update(ctx context.Context, r domain.SharedRow, was int64) (bool, error) {
	read, write := encode(r)
	really := rq.Stmt{SQL: `SELECT 1 FROM muninn_shared_space WHERE id = ? AND version = ? AND updated_at = ? AND deleted_at IS NULL`,
		Args: []any{r.ID, r.Version, r.UpdatedAt.UnixMilli()}}
	got, err := t.s.make(ctx, r.ID+"/"+ids.New("run"), really, rq.Stmt{SQL: `UPDATE muninn_shared_space
		SET name = ?, description = ?, read = ?, write = ?, version = ?, updated_at = ?
		WHERE tenant_id = ? AND id = ? AND version = ? AND deleted_at IS NULL`,
		Args: []any{r.Name, r.Description, read, write, r.Version, r.UpdatedAt.UnixMilli(), t.s.tenant, r.ID, was}})
	if err != nil {
		return false, taken(err)
	}
	if got[0].RowsAffected == 1 {
		return true, nil
	}
	// A statement that was sent twice finds its own work.
	held, found, err := t.Row(ctx, r.ID)
	return found && !held.Deleted && held.Version == r.Version && held.UpdatedAt.UnixMilli() == r.UpdatedAt.UnixMilli() &&
		held.Name == r.Name, err
}

// Finish says that the space has its header.
func (t SharedSpaces) Finish(ctx context.Context, id string) (bool, error) {
	got, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_shared_space SET state = 'ready'
		WHERE tenant_id = ? AND id = ? AND deleted_at IS NULL`, Args: []any{t.s.tenant, id}})
	if err != nil {
		return false, err
	}
	return got[0].RowsAffected == 1, nil
}

// Remove marks a row deleted. Its name becomes its id, which frees the name. The kept answer that told of it goes.
func (t SharedSpaces) Remove(ctx context.Context, id string, at time.Time) (bool, error) {
	got, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_shared_space
		SET name = id, deleted_at = ?, updated_at = ?, version = version + 1
		WHERE tenant_id = ? AND id = ? AND deleted_at IS NULL`,
		Args: []any{at.UnixMilli(), at.UnixMilli(), t.s.tenant, id}}, blank(rq.Stmt{SQL: `SELECT k.made FROM muninn_shared_space s
		JOIN muninn_request_key k ON k.made = s.id OR k.made LIKE s.id || '/%'
		WHERE s.tenant_id = ? AND s.id = ? AND s.deleted_at IS NOT NULL`, Args: []any{t.s.tenant, id}}))
	if err != nil {
		return false, err
	}
	return got[0].RowsAffected == 1, nil
}

// HeaderRemoved says that the header of a deleted space is gone.
func (t SharedSpaces) HeaderRemoved(ctx context.Context, id string) error {
	_, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_shared_space SET state = 'removed'
		WHERE tenant_id = ? AND id = ? AND deleted_at IS NOT NULL`, Args: []any{t.s.tenant, id}})
	return err
}

func groups(list string) []string {
	var out []string
	if json.Unmarshal([]byte(list), &out) != nil {
		return nil
	}
	return out
}
