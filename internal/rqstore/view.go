package rqstore

import (
	"context"
	"encoding/json"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/rq"
)

// Views is the table of the sections of the safe.
type Views struct{ s *Store }

// Views gives that table.
func (s *Store) Views() Views { return Views{s} }

const viewColumns = `id, position, title, description, icon, kind, source, config, visible_to, can_edit, enabled,
	min_template_version, version, created_at, updated_at`

func (t Views) some(ctx context.Context, where string, args ...any) ([]domain.View, error) {
	got, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: "SELECT " + viewColumns + " FROM muninn_view WHERE tenant_id = ? AND " +
		where, Args: append([]any{t.s.tenant}, args...)})
	if err != nil {
		return nil, err
	}
	var out []domain.View
	for got.Next() {
		var v domain.View
		var title, description, source, config, visible string
		var canEdit, enabled, created, updated int64
		if err := got.Scan(&v.ID, &v.Position, &title, &description, &v.Icon, &v.Kind, &source, &config, &visible,
			&canEdit, &enabled, &v.MinTemplateVersion, &v.Version, &created, &updated); err != nil {
			return nil, err
		}
		for _, f := range []struct {
			text string
			into any
		}{{title, &v.Title}, {description, &v.Description}, {source, &v.Source}, {config, &v.Config}} {
			if err := json.Unmarshal([]byte(f.text), f.into); err != nil {
				return nil, err
			}
		}
		// A list that does not read names nobody.
		v.Everyone, v.Groups = visible == allUsersView, groups(visible)
		v.CanEdit, v.Enabled = canEdit != 0, enabled != 0
		v.CreatedAt, v.UpdatedAt = time.UnixMilli(created).UTC(), time.UnixMilli(updated).UTC()
		out = append(out, v)
	}
	return out, nil
}

const allUsersView = `"all"`

// List gives every section, by position.
func (t Views) List(ctx context.Context) ([]domain.View, error) {
	return t.some(ctx, "1 ORDER BY position, id LIMIT ?", domain.MaxViews)
}

// Get gives one of them.
func (t Views) Get(ctx context.Context, id string) (domain.View, bool, error) {
	got, err := t.some(ctx, "id = ?", id)
	if err != nil || len(got) == 0 {
		return domain.View{}, false, err
	}
	return got[0], true, nil
}

// values are the columns from title to enabled, and the version of the template.
func values(v domain.View) ([]any, error) {
	var out []any
	description := v.Description
	if description == nil {
		description = domain.Texts{}
	}
	var visible any = append([]string{}, v.Groups...)
	if v.Everyone {
		visible = "all"
	}
	for _, f := range []any{v.Title, description, v.Source, v.Config, visible} {
		b, err := json.Marshal(f)
		if err != nil {
			return nil, err
		}
		out = append(out, string(b))
	}
	// title, description, icon, kind, source, config, visible_to, can_edit, enabled, min_template_version
	return []any{out[0], out[1], v.Icon, v.Kind, out[2], out[3], out[4], v.CanEdit, v.Enabled, v.MinTemplateVersion}, nil
}

// Insert puts a section at the end. The statement may be sent twice.
func (t Views) Insert(ctx context.Context, v domain.View) error {
	set, err := values(v)
	if err != nil {
		return err
	}
	args := append([]any{v.ID, t.s.tenant, t.s.tenant}, set...)
	args = append(args, v.Version, v.CreatedAt.UnixMilli(), v.UpdatedAt.UnixMilli(), v.ID, t.s.tenant, domain.MaxViews)
	really := rq.Stmt{SQL: `SELECT 1 FROM muninn_view WHERE id = ?`, Args: []any{v.ID}}
	if _, err := t.s.make(ctx, v.ID, really, rq.Stmt{SQL: `INSERT INTO muninn_view (id, tenant_id, position, title, description, icon,
		kind, source, config, visible_to, can_edit, enabled, min_template_version, version, created_at, updated_at)
		SELECT ?, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM muninn_view WHERE tenant_id = ?),
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM muninn_view WHERE id = ?)
			AND (SELECT COUNT(*) FROM muninn_view WHERE tenant_id = ?) < ?`, Args: args}); err != nil {
		return err
	}
	if _, found, err := t.Get(ctx, v.ID); err != nil || found {
		return err
	}
	return domain.ErrTooMany
}

// Update writes all but the position, if the row still has the version was.
func (t Views) Update(ctx context.Context, v domain.View, was int64) (bool, error) {
	set, err := values(v)
	if err != nil {
		return false, err
	}
	at := v.UpdatedAt.UnixMilli()
	got, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_view SET title = ?, description = ?, icon = ?, kind = ?, source = ?,
		config = ?, visible_to = ?, can_edit = ?, enabled = ?, min_template_version = ?, version = ?, updated_at = ?
		WHERE tenant_id = ? AND id = ? AND version = ?`, Args: append(set, v.Version, at, t.s.tenant, v.ID, was)})
	if err != nil {
		return false, err
	}
	if got[0].RowsAffected == 1 {
		return true, nil
	}
	// A statement that was sent twice finds its own work.
	held, found, err := t.Get(ctx, v.ID)
	return found && held.Version == v.Version && held.UpdatedAt.UnixMilli() == at, err
}

// Delete removes a section.
func (t Views) Delete(ctx context.Context, id string) (bool, error) {
	got, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `DELETE FROM muninn_view WHERE tenant_id = ? AND id = ?`, Args: []any{t.s.tenant, id}},
		blank(rq.Stmt{SQL: `SELECT ? WHERE NOT EXISTS (SELECT 1 FROM muninn_view WHERE tenant_id = ? AND id = ?)`, Args: []any{id, t.s.tenant, id}}))
	if err != nil {
		return false, err
	}
	return got[0].RowsAffected == 1, nil
}

// Order gives the sections the positions of their places in ids, in one transaction.
func (t Views) Order(ctx context.Context, ids []string) error {
	var list []rq.Stmt
	for i, id := range ids {
		list = append(list, rq.Stmt{SQL: `UPDATE muninn_view SET position = ? WHERE tenant_id = ? AND id = ?`,
			Args: []any{i + 1, t.s.tenant, id}})
	}
	if len(list) == 0 {
		return nil
	}
	_, err := t.s.db.Exec(ctx, list...)
	return err
}
