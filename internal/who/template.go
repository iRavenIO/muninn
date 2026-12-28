package who

// Templates: what a new space starts from, and who makes and changes them. That a caller may is said by the rules of the routes.

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/once"
)

// Templates is the tables of templates and their versions.
type Templates interface {
	// Start gives the newest active version of a template that is for this use; an empty id is the default one.
	Start(ctx context.Context, use, id string) (domain.TemplateStart, bool, error)
	// Steps gives what a version holds. One that is not there or does not read is an error.
	Steps(ctx context.Context, ref domain.TemplateRef) ([]domain.Step, error)
	// Use says that a space will be made from the template; from then on it cannot be deleted. It gives false for one
	// that is gone.
	Use(ctx context.Context, id string, at time.Time) (bool, error)
	// List and Row give the versions without their steps; only Row gives their revisions.
	List(ctx context.Context) ([]domain.Template, error)
	Row(ctx context.Context, id string) (domain.Template, bool, error)
	// Insert keeps a new template with its versions. It gives domain.ErrNameTaken and domain.ErrTooMany.
	Insert(ctx context.Context, t domain.Template) error
	// Update writes the name and whether it is the default, if the row still has the version was.
	Update(ctx context.Context, t domain.Template, was int64) (bool, error)
	// AddVersion keeps a new draft; SetSteps writes its steps; Move takes a version from one state to another, and one
	// that becomes active makes the active one past. Each gives false when the states are not as said.
	AddVersion(ctx context.Context, id string, v domain.TemplateVersion, name string) (bool, error)
	SetSteps(ctx context.Context, ref domain.TemplateRef, steps []domain.Step, corrects int, at time.Time, was string) (bool, error)
	Move(ctx context.Context, ref domain.TemplateRef, from, to string, at time.Time, was string) (bool, error)
	// Count writes how many spaces have reached a version and how many it failed for.
	Count(ctx context.Context, ref domain.TemplateRef, done, failed int64) error
	// Delete removes one that was never used. It gives false for one that was.
	Delete(ctx context.Context, id string) (bool, error)
}

// TemplateFiles makes the files of a template's steps, and says beforehand whether it can.
type TemplateFiles interface {
	Check(ctx context.Context, use string, steps []domain.Step) error
	// Version gives what makes them, and what runs the sql steps, for one version in one space. The template is named so
	// that the users of one do not keep those of another waiting.
	Version(template string) (func(ctx context.Context, step domain.Step) (space.Made, error), space.Alter)
	// CheckNext refuses the steps of a later version that could not bring a space up.
	CheckNext(ctx context.Context, earlier [][]domain.Step, steps []domain.Step, must bool) error
}

func unavailable(reason string) error {
	return errs.New("store_unavailable", map[string]any{"reason": reason})
}

// start chooses what a new space is made from, and marks it as used before anything names it. nil is nothing: an
// empty space.
func (g *Gate) start(ctx context.Context, use, id string) (*space.Template, error) {
	for range changes {
		t, found, err := g.Templates.Start(ctx, use, id)
		if err != nil || !found {
			return nil, err
		}
		if !t.Used {
			there, err := g.Templates.Use(ctx, t.ID, g.Clock.Now())
			if err != nil {
				return nil, err
			}
			if !there {
				continue // deleted since the look
			}
		}
		return &space.Template{ID: t.ID, Version: t.Version}, nil
	}
	return nil, unavailable("busy")
}

// TemplateList gives every template with its versions, without their steps. The revisions are told here, and so the
// steps they are computed from are read, one template at a time.
func (g *Gate) TemplateList(ctx context.Context) ([]domain.Template, error) {
	all, err := g.Templates.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Template, 0, len(all))
	for _, listed := range all {
		t, found, err := g.Templates.Row(ctx, listed.ID)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, t)
		}
	}
	return out, nil
}

// TemplateOne gives one of them, with the steps of its versions.
func (g *Gate) TemplateOne(ctx context.Context, id string) (domain.Template, error) {
	t, found, err := g.Templates.Row(ctx, id)
	if err != nil {
		return t, err
	}
	if !found {
		return t, errs.New("not_found")
	}
	for i := range t.Versions {
		v := &t.Versions[i]
		if v.Steps, err = g.Templates.Steps(ctx, domain.TemplateRef{ID: id, Version: v.Version}); err != nil {
			return t, err
		}
	}
	return t, nil
}

func templateName(in string) (string, error) {
	name := strings.TrimSpace(in)
	if name == "" || len([]rune(name)) > maxName || strings.ContainsFunc(name, unicode.IsControl) {
		return "", invalid("name", "not_a_name")
	}
	return name, nil
}

// AddTemplate makes a template with its version 1, active at once. Everything in it is tried before it is stored.
func (g *Gate) AddTemplate(ctx context.Context, c credential.Caller, r domain.TemplateRequest) (domain.Template, error) {
	var none domain.Template
	if id, ok := once.Found(ctx); ok {
		return g.template(ctx, id)
	}
	if r.Name == nil {
		return none, invalid("name", "missing")
	}
	name, err := templateName(*r.Name)
	if err != nil {
		return none, err
	}
	if r.For != domain.ForUser && r.For != domain.ForShared {
		return none, invalid("for", "user_or_shared")
	}
	if err := g.Files.Check(ctx, r.For, r.Steps); err != nil {
		return none, err
	}
	now := g.Clock.Now()
	t := domain.Template{ID: ids.New(domain.TemplatePrefix), Name: name, For: r.For, Default: r.Default != nil && *r.Default,
		Version: 1, CreatedAt: now, UpdatedAt: now, Versions: []domain.TemplateVersion{{Version: 1, State: domain.VersionActive,
			MadeBy: actorOf(c).ID, MadeAt: now, ActivatedAt: now, Steps: r.Steps}}}
	if t.Versions[0].Revision, err = domain.RevisionOf(t.Versions[0].Steps, 0); err != nil {
		return none, err
	}
	switch err := g.Templates.Insert(ctx, t); {
	case errors.Is(err, domain.ErrNameTaken):
		return none, taken()
	case errors.Is(err, domain.ErrTooMany):
		return none, errs.New("invalid_request", map[string]any{"reason": "too_many", "max": domain.MaxTemplates})
	case err != nil:
		return none, err
	}
	g.audit(ctx, actorOf(c), "template", t.ID)
	return t, nil
}

// ChangeTemplate changes the name of a template and whether it is the default. What a version holds never changes.
func (g *Gate) ChangeTemplate(ctx context.Context, c credential.Caller, id string, r domain.TemplateRequest) (domain.Template, error) {
	var none domain.Template
	if r.Version <= 0 {
		return none, invalid("version", "missing")
	}
	t, found, err := g.Templates.Row(ctx, id)
	if err != nil {
		return none, err
	}
	if !found {
		return none, errs.New("not_found")
	}
	conflict := errs.New("version_conflict", map[string]any{"version": t.Version})
	if r.Version != t.Version {
		return none, conflict
	}
	if r.Name != nil {
		if t.Name, err = templateName(*r.Name); err != nil {
			return none, err
		}
	}
	if r.Default != nil {
		t.Default = *r.Default
	}
	t.Version, t.UpdatedAt = r.Version+1, g.Clock.Now()
	done, err := g.Templates.Update(ctx, t, r.Version)
	switch {
	case errors.Is(err, domain.ErrNameTaken):
		return none, taken()
	case err != nil:
		return none, err
	case !done:
		return none, conflict
	}
	g.audit(ctx, actorOf(c), "template", id)
	return t, nil
}

// RemoveTemplate deletes a template that no space was ever made from: a space names the one it came from for good.
func (g *Gate) RemoveTemplate(ctx context.Context, c credential.Caller, id string) error {
	_, found, err := g.Templates.Row(ctx, id)
	if err != nil || !found {
		return err
	}
	gone, err := g.Templates.Delete(ctx, id)
	if err != nil {
		return err
	}
	if !gone {
		return errs.New("in_use")
	}
	g.audit(ctx, actorOf(c), "template", id)
	return nil
}
