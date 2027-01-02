package rqstore

import (
	"context"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/rq"
)

// Templates is the tables of templates and their versions.
type Templates struct{ s *Store }

// Templates gives those tables.
func (s *Store) Templates() Templates { return Templates{s} }

// Start gives the newest active version of a template that is for this use; an empty id is the default one.
func (t Templates) Start(ctx context.Context, use, id string) (domain.TemplateStart, bool, error) {
	which, arg := "t.id = ?", any(id)
	if id == "" {
		which, arg = "t.is_default = ?", 1
	}
	rows, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT t.id, v.version, t.used_at FROM muninn_template AS t
		JOIN muninn_template_version AS v ON v.template_id = t.id AND v.tenant_id = t.tenant_id AND v.state = 'active'
		WHERE t.tenant_id = ? AND t."for" = ? AND ` + which + ` ORDER BY v.version DESC LIMIT 1`, Args: []any{t.s.tenant, use, arg}})
	if err != nil || !rows.Next() {
		return domain.TemplateStart{}, false, err
	}
	var out domain.TemplateStart
	var used *int64
	if err := rows.Scan(&out.ID, &out.Version, &used); err != nil {
		return domain.TemplateStart{}, false, err
	}
	out.Used = used != nil
	return out, true, nil
}

// Steps gives what a version holds.
func (t Templates) Steps(ctx context.Context, ref domain.TemplateRef) ([]domain.Step, error) {
	var steps string
	err := t.s.db.QueryOne(ctx, rq.Weak, rq.Stmt{SQL: `SELECT steps FROM muninn_template_version
		WHERE tenant_id = ? AND template_id = ? AND version = ?`, Args: []any{t.s.tenant, ref.ID, ref.Version}}, &steps)
	if errs.Is(err, "not_found") {
		return nil, errs.New("internal_error")
	}
	if err != nil {
		return nil, err
	}
	return domain.DecodeSteps(steps)
}

// Use says that a space will be made from the template.
func (t Templates) Use(ctx context.Context, id string, at time.Time) (bool, error) {
	got, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_template SET used_at = COALESCE(used_at, ?)
		WHERE tenant_id = ? AND id = ?`, Args: []any{at.UnixMilli(), t.s.tenant, id}})
	if err != nil {
		return false, err
	}
	return got[0].RowsAffected == 1, nil
}

// some reads the templates that where names, with their versions, by name. Only with revisions are the steps read,
// which a revision is computed from: those of all versions of all templates are more than one answer of rqlite holds.
func (t Templates) some(ctx context.Context, revisions bool, where string, args ...any) ([]domain.Template, error) {
	column := "''"
	if revisions {
		column = "v.steps"
	}
	rows, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT t.id, t.name, t."for", t.is_default, t.version, t.used_at,
		t.created_at, t.updated_at, v.version, v.state, v.made_by, v.made_at, v.activated_at, v.spaces_done, v.spaces_failed, v.corrects, ` + column + `
		FROM muninn_template AS t JOIN muninn_template_version AS v ON v.template_id = t.id AND v.tenant_id = t.tenant_id
		WHERE t.tenant_id = ? AND ` + where + ` ORDER BY t.name, v.version`, Args: append([]any{t.s.tenant}, args...)})
	if err != nil {
		return nil, err
	}
	at := func(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
	var out []domain.Template
	for rows.Next() {
		var r domain.Template
		var v domain.TemplateVersion
		var isDefault, created, updated, madeAt int64
		var steps string
		var used, activated *int64
		if err := rows.Scan(&r.ID, &r.Name, &r.For, &isDefault, &r.Version, &used, &created, &updated,
			&v.Version, &v.State, &v.MadeBy, &madeAt, &activated, &v.SpacesDone, &v.SpacesFailed, &v.Corrects, &steps); err != nil {
			return nil, err
		}
		if revisions {
			v.Revision = domain.Revision(steps, v.Corrects)
		}
		if n := len(out); n == 0 || out[n-1].ID != r.ID {
			r.Default, r.Used, r.CreatedAt, r.UpdatedAt = isDefault == 1, used != nil, at(created), at(updated)
			out = append(out, r)
		}
		v.MadeAt = at(madeAt)
		if activated != nil {
			v.ActivatedAt = at(*activated)
		}
		last := &out[len(out)-1]
		last.Versions = append(last.Versions, v)
	}
	return out, nil
}

// List gives every template, by name, without the revisions of the versions.
func (t Templates) List(ctx context.Context) ([]domain.Template, error) {
	return t.some(ctx, false, "1 = 1")
}

// Row gives one of them.
func (t Templates) Row(ctx context.Context, id string) (domain.Template, bool, error) {
	got, err := t.some(ctx, true, "t.id = ?", id)
	if err != nil || len(got) == 0 {
		return domain.Template{}, false, err
	}
	return got[0], true, nil
}

// Insert keeps a new template with its versions. The default that was, if this is one, gives way in the same
// transaction, and only when the new row is written by it: the statements may be sent twice.
func (t Templates) Insert(ctx context.Context, r domain.Template) error {
	made, updated := r.CreatedAt.UnixMilli(), r.UpdatedAt.UnixMilli()
	const isNew = `NOT EXISTS (SELECT 1 FROM muninn_template WHERE id = ?)
		AND (SELECT COUNT(*) FROM muninn_template WHERE tenant_id = ?) < ?`
	when := []any{r.ID, t.s.tenant, domain.MaxTemplates}
	var list []rq.Stmt
	if r.Default {
		list = append(list, rq.Stmt{SQL: `UPDATE muninn_template SET is_default = 0, version = version + 1, updated_at = ?
			WHERE tenant_id = ? AND "for" = ? AND is_default = 1 AND ` + isNew, Args: append([]any{updated, t.s.tenant, r.For}, when...)})
	}
	list = append(list, rq.Stmt{SQL: `INSERT INTO muninn_template
		(id, name, "for", is_default, version, tenant_id, created_at, updated_at) SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE ` + isNew,
		Args: append([]any{r.ID, r.Name, r.For, r.Default, r.Version, t.s.tenant, made, updated}, when...)})
	for _, v := range r.Versions {
		steps, err := domain.EncodeSteps(v.Steps)
		if err != nil {
			return err
		}
		var activated any
		if !v.ActivatedAt.IsZero() {
			activated = v.ActivatedAt.UnixMilli()
		}
		list = append(list, rq.Stmt{SQL: `INSERT INTO muninn_template_version
			(template_id, version, steps, state, made_by, made_at, activated_at, tenant_id, created_at, updated_at)
			SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM muninn_template WHERE id = ?)
				AND NOT EXISTS (SELECT 1 FROM muninn_template_version WHERE template_id = ? AND version = ?)`,
			Args: []any{r.ID, v.Version, steps, v.State, v.MadeBy, v.MadeAt.UnixMilli(), activated, t.s.tenant, made, updated,
				r.ID, r.ID, v.Version}})
	}
	really := rq.Stmt{SQL: `SELECT 1 FROM muninn_template WHERE id = ?`, Args: []any{r.ID}}
	if _, err := t.s.make(ctx, r.ID, really, list...); err != nil {
		return taken(err)
	}
	if _, found, err := t.Row(ctx, r.ID); err != nil || found {
		return err
	}
	return domain.ErrTooMany
}

// Update writes the name and whether it is the default, if the row still has the version was. The default that was
// gives way in the same transaction, under the same condition.
func (t Templates) Update(ctx context.Context, r domain.Template, was int64) (bool, error) {
	at := r.UpdatedAt.UnixMilli()
	var list []rq.Stmt
	if r.Default {
		list = append(list, rq.Stmt{SQL: `UPDATE muninn_template SET is_default = 0, version = version + 1, updated_at = ?
			WHERE tenant_id = ? AND "for" = ? AND is_default = 1 AND id <> ?
				AND EXISTS (SELECT 1 FROM muninn_template WHERE tenant_id = ? AND id = ? AND version = ?)`,
			Args: []any{at, t.s.tenant, r.For, r.ID, t.s.tenant, r.ID, was}})
	}
	list = append(list, rq.Stmt{SQL: `UPDATE muninn_template SET name = ?, is_default = ?, version = ?, updated_at = ?
		WHERE tenant_id = ? AND id = ? AND version = ?`, Args: []any{r.Name, r.Default, r.Version, at, t.s.tenant, r.ID, was}})
	got, err := t.s.db.Exec(ctx, list...)
	if err != nil {
		return false, taken(err)
	}
	if got[len(got)-1].RowsAffected == 1 {
		return true, nil
	}
	// A statement that was sent twice finds its own work.
	held, found, err := t.Row(ctx, r.ID)
	return found && held.Version == r.Version && held.UpdatedAt.UnixMilli() == at && held.Name == r.Name && held.Default == r.Default, err
}

// Delete removes one that was never used, with its versions. It gives false for one that was.
func (t Templates) Delete(ctx context.Context, id string) (bool, error) {
	// Proof: a member asked for it, and used_at says that no space was begun with it.
	if _, err := t.s.db.Exec(ctx,
		rq.Stmt{SQL: `DELETE FROM muninn_template_version WHERE tenant_id = ? AND template_id = ?
			AND EXISTS (SELECT 1 FROM muninn_template WHERE tenant_id = ? AND id = ? AND used_at IS NULL)`,
			Args: []any{t.s.tenant, id, t.s.tenant, id}},
		rq.Stmt{SQL: `DELETE FROM muninn_template WHERE tenant_id = ? AND id = ? AND used_at IS NULL`,
			Args: []any{t.s.tenant, id}},
		blank(rq.Stmt{SQL: `SELECT made FROM muninn_request_key WHERE (made = ? OR made LIKE ? || '/%')
			AND NOT EXISTS (SELECT 1 FROM muninn_template WHERE tenant_id = ? AND id = ?)`, Args: []any{id, id, t.s.tenant, id}})); err != nil {
		return false, err
	}
	_, found, err := t.Row(ctx, id)
	return !found, err
}

func (t Templates) version(ctx context.Context, ref domain.TemplateRef) (state, steps string, found bool, err error) {
	rows, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT state, steps FROM muninn_template_version
		WHERE tenant_id = ? AND template_id = ? AND version = ?`, Args: []any{t.s.tenant, ref.ID, ref.Version}})
	if err != nil || !rows.Next() {
		return "", "", false, err
	}
	err = rows.Scan(&state, &steps)
	return state, steps, err == nil, err
}

// AddVersion keeps a new draft. It gives false when the template has one, or a version with that number. name is what
// the Idempotency-Key of the request remembers it by.
func (t Templates) AddVersion(ctx context.Context, id string, v domain.TemplateVersion, name string) (bool, error) {
	steps, err := domain.EncodeSteps(v.Steps)
	if err != nil {
		return false, err
	}
	at := v.MadeAt.UnixMilli()
	really := rq.Stmt{SQL: `SELECT 1 FROM muninn_template_version WHERE template_id = ? AND version = ? AND made_by = ?
		AND created_at = ?`, Args: []any{id, v.Version, v.MadeBy, at}}
	got, err := t.s.make(ctx, name, really, rq.Stmt{SQL: `INSERT OR IGNORE INTO muninn_template_version
		(template_id, version, steps, state, made_by, made_at, tenant_id, created_at, updated_at, corrects)
		SELECT ?, ?, ?, 'draft', ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM muninn_template WHERE tenant_id = ? AND id = ?)`,
		Args: []any{id, v.Version, steps, v.MadeBy, at, t.s.tenant, at, at, v.Corrects, t.s.tenant, id}})
	if err != nil {
		return false, err
	}
	if got[0].RowsAffected == 1 {
		return true, nil
	}
	// A statement that was sent twice finds its own work.
	state, held, found, err := t.version(ctx, domain.TemplateRef{ID: id, Version: v.Version})
	return found && state == domain.VersionDraft && held == steps, err
}

// row reads what a version holds, for a writer that named the revision it has read.
func (t Templates) row(ctx context.Context, ref domain.TemplateRef) (state, steps string, corrects int, found bool, err error) {
	rows, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT state, steps, corrects FROM muninn_template_version
		WHERE tenant_id = ? AND template_id = ? AND version = ?`, Args: []any{t.s.tenant, ref.ID, ref.Version}})
	if err != nil || !rows.Next() {
		return "", "", 0, false, err
	}
	err = rows.Scan(&state, &steps, &corrects)
	return state, steps, corrects, err == nil, err
}

// same gives the condition under which a statement writes: with a revision, that the version still holds what that
// revision names. It gives false when it does not now.
func (t Templates) same(ctx context.Context, ref domain.TemplateRef, was string) (string, []any, bool, error) {
	if was == "" {
		return "", nil, true, nil
	}
	_, steps, corrects, found, err := t.row(ctx, ref)
	if err != nil || !found || domain.Revision(steps, corrects) != was {
		return "", nil, false, err
	}
	return " AND steps = ? AND corrects = ?", []any{steps, corrects}, true, nil
}

// SetSteps writes the steps of a draft. It gives false for a version that is not one, and, with the revision that the
// writer has read, for one that holds something else now; the comparison is part of the write.
func (t Templates) SetSteps(ctx context.Context, ref domain.TemplateRef, steps []domain.Step, corrects int, at time.Time, was string) (bool, error) {
	text, err := domain.EncodeSteps(steps)
	if err != nil {
		return false, err
	}
	cond, held, ok, err := t.same(ctx, ref, was)
	if err != nil || !ok {
		return false, err
	}
	got, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_template_version SET steps = ?, corrects = ?, updated_at = ?
		WHERE tenant_id = ? AND template_id = ? AND version = ? AND state = 'draft'` + cond,
		Args: append([]any{text, corrects, at.UnixMilli(), t.s.tenant, ref.ID, ref.Version}, held...)})
	if err != nil {
		return false, err
	}
	if got[0].RowsAffected == 1 {
		return true, nil
	}
	// A statement that was sent twice finds its own work.
	state, now, c, found, err := t.row(ctx, ref)
	return found && state == domain.VersionDraft && now == text && c == corrects, err
}

// Move takes a version from the state from to the state to. One that becomes active makes the active one past, in the
// same transaction. It gives false when the version is in neither state; a repeat finds it in to and gives true. With a
// revision it moves only what that revision names.
func (t Templates) Move(ctx context.Context, ref domain.TemplateRef, from, to string, at time.Time, was string) (bool, error) {
	ms := at.UnixMilli()
	cond, held, ok, err := t.same(ctx, ref, was)
	if err != nil || !ok {
		return false, err
	}
	with := func(args ...any) []any { return append(args, held...) }
	var list []rq.Stmt
	if to == domain.VersionActive {
		list = append(list, rq.Stmt{SQL: `UPDATE muninn_template_version SET state = 'past', updated_at = ?
			WHERE tenant_id = ? AND template_id = ? AND state = 'active' AND version != ? AND EXISTS (SELECT 1
			FROM muninn_template_version WHERE tenant_id = ? AND template_id = ? AND version = ? AND state = ?` + cond + `)`,
			Args: with(ms, t.s.tenant, ref.ID, ref.Version, t.s.tenant, ref.ID, ref.Version, from)})
	}
	// A draft that corrects the waiting version takes its place: that one is past, in the same transaction.
	if from == domain.VersionDraft {
		list = append(list, rq.Stmt{SQL: `UPDATE muninn_template_version SET state = 'past', updated_at = ?
			WHERE tenant_id = ? AND template_id = ? AND state = 'waiting' AND version = (SELECT corrects
			FROM muninn_template_version WHERE tenant_id = ? AND template_id = ? AND version = ? AND state = 'draft'` + cond + `)`,
			Args: with(ms, t.s.tenant, ref.ID, t.s.tenant, ref.ID, ref.Version)})
	}
	activated := ""
	args := []any{to, ms}
	if to == domain.VersionActive {
		activated, args = ", activated_at = ?", append(args, ms)
	}
	// Of two that are published at once, the second finds another waiting and changes nothing.
	list = append(list, rq.Stmt{SQL: `UPDATE OR IGNORE muninn_template_version SET state = ?, updated_at = ?` + activated + `
		WHERE tenant_id = ? AND template_id = ? AND version = ? AND state = ?` + cond,
		Args: with(append(args, t.s.tenant, ref.ID, ref.Version, from)...)})
	if _, err := t.s.db.Exec(ctx, list...); err != nil {
		return false, err
	}
	// The state alone does not say that it is this writer's: another may have changed the draft and published it since.
	state, now, corrects, found, err := t.row(ctx, ref)
	return found && state == to && (was == "" || domain.Revision(now, corrects) == was), err
}

// Count writes the counters of a version.
func (t Templates) Count(ctx context.Context, ref domain.TemplateRef, done, failed int64) error {
	_, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_template_version SET spaces_done = ?, spaces_failed = ?
		WHERE tenant_id = ? AND template_id = ? AND version = ?`, Args: []any{done, failed, t.s.tenant, ref.ID, ref.Version}})
	return err
}
