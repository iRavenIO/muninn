package who

// The sections of the safe: who is shown which, and who may set them. What a
// section names is held against the default template of users, or against the shared space it names.

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/once"
)

const (
	viewKind = "view"
	// schemaTime is what reading the schema of a table file may take.
	schemaTime = 2 * time.Second
)

// Views is the table of sections.
type Views interface {
	// List gives every section, by position.
	List(ctx context.Context) ([]domain.View, error)
	Get(ctx context.Context, id string) (domain.View, bool, error)
	// Insert puts a section at the end. It gives domain.ErrTooMany.
	Insert(ctx context.Context, v domain.View) error
	// Update writes all but the position, if the row still has the version was.
	Update(ctx context.Context, v domain.View, was int64) (bool, error)
	Delete(ctx context.Context, id string) (bool, error)
	// Order gives the sections the positions of their places in ids.
	Order(ctx context.Context, ids []string) error
}

// ViewPatch is what a request asks a section to be; a field left nil stays as it is.
type ViewPatch struct {
	Version            int64
	Title, Description domain.Texts
	Icon, Kind         *string
	Source             *domain.ViewSource
	Config             *domain.ViewConfig
	Everyone           *bool // with Groups
	Groups             []string
	CanEdit, Enabled   *bool
	MinTemplateVersion *int
}

func (p ViewPatch) apply(v domain.View) domain.View {
	set := func(to *string, from *string) {
		if from != nil {
			*to = *from
		}
	}
	flag := func(to *bool, from *bool) {
		if from != nil {
			*to = *from
		}
	}
	if p.Title != nil {
		v.Title = p.Title
	}
	if p.Description != nil {
		v.Description = p.Description
	}
	set(&v.Icon, p.Icon)
	set(&v.Kind, p.Kind)
	if p.Source != nil {
		v.Source = *p.Source
	}
	if p.Config != nil {
		v.Config = *p.Config
	}
	if p.Everyone != nil {
		v.Everyone, v.Groups = *p.Everyone, p.Groups
	}
	flag(&v.CanEdit, p.CanEdit)
	flag(&v.Enabled, p.Enabled)
	if p.MinTemplateVersion != nil {
		v.MinTemplateVersion = *p.MinTemplateVersion
	}
	if v.Kind == domain.ViewForm && v.Source.Row == nil {
		v.Source.Row = &domain.ViewRow{}
	}
	return v
}

// signedIn lets in only a person who signed in to a page of the installation: no key and no application.
func (g *Gate) signedIn(ctx context.Context, c credential.Caller) error {
	if !firstParty(c) {
		return forbidden()
	}
	return g.alive(ctx, c.User)
}

// ViewsFor are the sections that the signed-in user is shown: the enabled ones that are for everyone or for a group
// that the published record of the user names. What a token or a page says of groups is not asked.
func (g *Gate) ViewsFor(ctx context.Context, c credential.Caller) ([]domain.View, error) {
	if err := g.signedIn(ctx, c); err != nil {
		return nil, err
	}
	p, found, err := g.Users.Published(ctx, c.User)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, forbidden()
	}
	all, err := g.Views.List(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(v domain.View) bool { return !v.Enabled || !v.VisibleTo(p.Groups) }), nil
}

// AllViews are every section, for who sets them. That the caller's role may is said by the route's rule.
func (g *Gate) AllViews(ctx context.Context, c credential.Caller) ([]domain.View, error) {
	if err := g.signedIn(ctx, c); err != nil {
		return nil, err
	}
	return g.Views.List(ctx)
}

// OneView is one of them.
func (g *Gate) OneView(ctx context.Context, c credential.Caller, id string) (domain.View, error) {
	if err := g.signedIn(ctx, c); err != nil {
		return domain.View{}, err
	}
	return g.view(ctx, id)
}

func (g *Gate) view(ctx context.Context, id string) (domain.View, error) {
	if !ids.Valid(id, domain.ViewPrefix) {
		return domain.View{}, errs.New("not_found")
	}
	v, found, err := g.Views.Get(ctx, id)
	if err == nil && !found {
		err = errs.New("not_found")
	}
	return v, err
}

// AddView makes a section, at the end of the list.
func (g *Gate) AddView(ctx context.Context, c credential.Caller, route string, p ViewPatch) (domain.View, error) {
	var none domain.View
	if err := g.signedIn(ctx, c); err != nil {
		return none, err
	}
	if id, ok := once.Found(ctx); ok {
		return g.view(ctx, id)
	}
	now := g.Clock.Now()
	v := p.apply(domain.View{ID: ids.New(domain.ViewPrefix), Icon: "folder", Everyone: true, CanEdit: true, Enabled: true,
		MinTemplateVersion: 1, Version: 1, CreatedAt: now, UpdatedAt: now})
	if err := g.checkView(ctx, c, route, v, p.Everyone != nil, true); err != nil {
		return none, err
	}
	err := g.Views.Insert(ctx, v)
	if errors.Is(err, domain.ErrTooMany) {
		err = errs.New("invalid_request", map[string]any{"field": "views", "reason": "too_many", "max": domain.MaxViews})
	}
	if err != nil {
		return none, err
	}
	g.audit(ctx, actorOf(c), viewKind, v.ID)
	return g.view(ctx, v.ID)
}

// ChangeView changes a section; the result is checked as a new one is.
func (g *Gate) ChangeView(ctx context.Context, c credential.Caller, route, id string, p ViewPatch) (domain.View, error) {
	var none domain.View
	if err := g.signedIn(ctx, c); err != nil {
		return none, err
	}
	if p.Version <= 0 {
		return none, domain.ViewError("version", "missing")
	}
	old, err := g.view(ctx, id)
	if err != nil {
		return none, err
	}
	if old.Version != p.Version {
		return none, errs.New("version_conflict", map[string]any{"version": old.Version})
	}
	v := p.apply(old)
	v.Version, v.UpdatedAt = old.Version+1, g.Clock.Now()
	// What the section names is looked at again when the request says what it shows, and when it is switched on: else
	// one that no longer fits could not be switched off, renamed or moved.
	names := p.Kind != nil || p.Source != nil || p.Config != nil || p.MinTemplateVersion != nil || v.Enabled && !old.Enabled
	if err := g.checkView(ctx, c, route, v, p.Everyone != nil, names); err != nil {
		return none, err
	}
	done, err := g.Views.Update(ctx, v, old.Version)
	if err == nil && !done {
		err = errs.New("version_conflict")
	}
	if err != nil {
		return none, err
	}
	g.audit(ctx, actorOf(c), viewKind, v.ID)
	return g.view(ctx, v.ID)
}

// RemoveView removes a section. What it showed stays where it is.
func (g *Gate) RemoveView(ctx context.Context, c credential.Caller, id string) error {
	if err := g.signedIn(ctx, c); err != nil {
		return err
	}
	if _, err := g.view(ctx, id); err != nil {
		return err
	}
	if _, err := g.Views.Delete(ctx, id); err != nil {
		return err
	}
	g.audit(ctx, actorOf(c), viewKind, id)
	return nil
}

// OrderViews puts the sections in the order of ids, which names every one once.
func (g *Gate) OrderViews(ctx context.Context, c credential.Caller, order []string) ([]domain.View, error) {
	if err := g.signedIn(ctx, c); err != nil {
		return nil, err
	}
	all, err := g.Views.List(ctx)
	if err != nil {
		return nil, err
	}
	have := map[string]int{}
	for i, v := range all {
		have[v.ID] = i
	}
	var moved []string
	for i, id := range order {
		at, known := have[id]
		if !known {
			return nil, domain.ViewError("ids", "not_the_sections")
		}
		delete(have, id)
		if at != i {
			moved = append(moved, id)
		}
	}
	if len(have) > 0 || len(order) != len(all) {
		return nil, domain.ViewError("ids", "not_the_sections")
	}
	if err := g.Views.Order(ctx, order); err != nil {
		return nil, err
	}
	for _, id := range moved {
		g.audit(ctx, actorOf(c), viewKind, id)
	}
	return g.Views.List(ctx)
}

// checkView holds a section to its form, its groups to those there are, and its names to what is there. groups says
// that the request names who sees it, names that what it shows has to be looked at.
func (g *Gate) checkView(ctx context.Context, c credential.Caller, route string, v domain.View, groups, names bool) error {
	if err := domain.CheckView(v, g.defaultLanguage(ctx)); err != nil {
		return err
	}
	if groups && len(v.Groups) > 0 {
		existing, known, err := g.Groups.Existing(ctx)
		if err != nil {
			return err
		}
		if !known {
			return errs.New("store_unavailable", map[string]any{"store": "cache"})
		}
		if slices.ContainsFunc(v.Groups, func(id string) bool { return !existing[id] }) {
			return domain.ViewError("visible_to", "unknown_group")
		}
	}
	if !names {
		return nil
	}
	switch v.Kind {
	case domain.ViewMemory:
		return nil
	case domain.ViewNotes, domain.ViewFiles:
		if v.Source.Space != "" {
			return g.folderInSpace(ctx, c, route, v.Source)
		}
		return g.folderInTemplate(ctx, v.Source.Folder)
	}
	var schema sqlbox.Schema
	var err error
	if v.Source.Space != "" {
		schema, err = g.schemaInSpace(ctx, c, route, v.Source)
	} else {
		schema, err = g.schemaInTemplate(ctx, v.Source.File)
	}
	if err != nil {
		return err
	}
	return namesAreThere(v, schema)
}

func (g *Gate) defaultLanguage(ctx context.Context) string {
	if g.DefaultLanguage != nil {
		if l := g.DefaultLanguage(ctx); l != "" {
			return l
		}
	}
	return "en"
}

// defaultSteps are those of the newest active version of the default template of users.
func (g *Gate) defaultSteps(ctx context.Context, field string) ([]domain.Step, error) {
	from, found, err := g.Templates.Start(ctx, domain.ForUser, "")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, domain.ViewError(field, "no_default_template")
	}
	return g.Templates.Steps(ctx, from.TemplateRef)
}

func (g *Gate) folderInTemplate(ctx context.Context, folder string) error {
	steps, err := g.defaultSteps(ctx, "source.folder")
	if err != nil {
		return err
	}
	for _, s := range steps {
		if strings.HasPrefix(s.Target(), folder+"/") {
			return nil
		}
	}
	return domain.ViewError("source.folder", "unknown_folder")
}

func (g *Gate) schemaInTemplate(ctx context.Context, file string) (sqlbox.Schema, error) {
	steps, err := g.defaultSteps(ctx, "source.file")
	if err != nil {
		return sqlbox.Schema{}, err
	}
	for _, s := range steps {
		if s.Step == domain.StepTable && s.Path == file {
			return g.TableSchema(ctx, s.Statements)
		}
	}
	return sqlbox.Schema{}, domain.ViewError("source.file", "unknown_file")
}

// reading opens a shared space that a section names, for a caller who may read it. One who may not gets the same
// answer whether the space is there or not: a section is no way to ask what a space holds.
func (g *Gate) reading(ctx context.Context, c credential.Caller, route, space string) (*Reader, *domain.State, error) {
	no := domain.ViewError("source.space", "not_readable")
	a, err := g.Resolve(ctx, c, space, true)
	if closed(err) {
		return nil, nil, no
	}
	if err != nil {
		return nil, nil, err
	}
	if !a.CanRead() {
		return nil, nil, no
	}
	rd, err := a.Read(ctx, Opening{Route: route})
	if closed(err) {
		return nil, nil, no
	}
	if err != nil {
		return nil, nil, err
	}
	st, err := rd.State(ctx)
	return rd, st, err
}

func (g *Gate) folderInSpace(ctx context.Context, c credential.Caller, route string, s domain.ViewSource) error {
	_, st, err := g.reading(ctx, c, route, s.Space)
	if err != nil {
		return err
	}
	for _, f := range st.Files {
		if f.DeletedAt == nil && strings.HasPrefix(f.Path, s.Folder+"/") {
			return nil
		}
	}
	return domain.ViewError("source.folder", "unknown_folder")
}

func (g *Gate) schemaInSpace(ctx context.Context, c credential.Caller, route string, s domain.ViewSource) (sqlbox.Schema, error) {
	var none sqlbox.Schema
	rd, st, err := g.reading(ctx, c, route, s.Space)
	if err != nil {
		return none, err
	}
	f := st.At(s.File)
	if f == nil || domain.Own(f.Path) || f.Kind != domain.KindTable {
		return none, domain.ViewError("source.file", "unknown_file")
	}
	v := f.Versions[len(f.Versions)-1]
	if v.Size > g.Spaces.Limits(true).FileBytes {
		return none, domain.ViewError("source.file", "file_too_large")
	}
	body, _, err := rd.Open(ctx, f.ID, v.N)
	if err != nil {
		return none, err
	}
	defer func() { _ = body.Close() }()
	file, err := sqlbox.Load(body, v.Size)
	if err != nil {
		return none, err
	}
	defer file.Close()
	within, stop := sqlbox.Within(ctx, schemaTime)
	defer stop()
	d, err := sqlbox.OpenRead(within, file)
	if err != nil {
		return none, err
	}
	defer d.Close()
	return d.Schema(within)
}

// namesAreThere refuses a table, a column or a key that the file does not have, naming the field.
func namesAreThere(v domain.View, schema sqlbox.Schema) error {
	at := slices.IndexFunc(schema.Tables, func(t sqlbox.Table) bool { return t.Name == v.Source.Table })
	if at < 0 {
		return domain.ViewError("source.table", "unknown_table")
	}
	has := map[string]bool{}
	for _, c := range schema.Tables[at].Columns {
		has[c.Name] = true
	}
	for i, c := range v.Config.Columns {
		if !has[c.Name] {
			return domain.ViewError("config.columns."+strconv.Itoa(i)+".name", "unknown_column")
		}
	}
	rowid := !schema.Tables[at].WithoutRowid
	known := func(name string) bool { return has[name] || name == "rowid" && rowid }
	if v.Config.Key == nil && !rowid {
		return domain.ViewError("config.key", "key_needed")
	}
	if k := v.Config.Key; k != nil && !known(*k) {
		return domain.ViewError("config.key", "unknown_column")
	}
	if s := v.Config.Sort; s != nil && !known(s.Column) {
		return domain.ViewError("config.sort.column", "unknown_column")
	}
	return nil
}

// dropViewGroup takes a removed group out of one section. A list that is empty by it names nobody.
func (g *Gate) dropViewGroup(ctx context.Context, group, id string) error {
	for range changes {
		v, found, err := g.Views.Get(ctx, id)
		if err != nil || !found || !slices.Contains(v.Groups, group) {
			return err
		}
		was := v.Version
		v.Groups = without(v.Groups, func(x string) bool { return x == group })
		v.Version, v.UpdatedAt = was+1, g.Clock.Now()
		done, err := g.Views.Update(ctx, v, was)
		if err != nil {
			return err
		}
		if done {
			g.audit(ctx, muninn, viewKind, id)
			return nil
		}
	}
	logx.Event(ctx, "muninn.view.group_stays")
	return errs.New("version_conflict")
}
