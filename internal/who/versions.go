package who

// The versions of a template after the first.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/once"
)

const versionKind = "template"

// template gives a template with its versions, without their steps.
func (g *Gate) template(ctx context.Context, id string) (domain.Template, error) {
	t, found, err := g.Templates.Row(ctx, id)
	if err == nil && !found {
		err = errs.New("not_found")
	}
	return t, err
}

func versionOf(t domain.Template, n int) (domain.TemplateVersion, error) {
	for _, v := range t.Versions {
		if v.Version == n {
			return v, nil
		}
	}
	return domain.TemplateVersion{}, errs.New("not_found")
}

func inState(t domain.Template, state string) (domain.TemplateVersion, bool) {
	for _, v := range t.Versions {
		if v.State == state {
			return v, true
		}
	}
	return domain.TemplateVersion{}, false
}

// path are the steps that a space goes through from nothing to the version to.
func (g *Gate) path(ctx context.Context, t domain.Template, to int) ([][]domain.Step, error) {
	var out [][]domain.Step
	for v := domain.NextVersion(t.Versions, 0, to); v != 0; v = domain.NextVersion(t.Versions, v, to) {
		steps, err := g.Templates.Steps(ctx, domain.TemplateRef{ID: t.ID, Version: v})
		if err != nil {
			return nil, err
		}
		out = append(out, steps)
	}
	return out, nil
}

// checkSteps refuses the steps of the version n. One that corrects the version before has to bring up a space that
// has not had that one, and a space that has.
func (g *Gate) checkSteps(ctx context.Context, t domain.Template, n, corrects int, steps []domain.Step) error {
	ends := []int{n - 1}
	if corrects != 0 {
		v, err := versionOf(t, corrects)
		if corrects != n-1 || err != nil || v.State != domain.VersionActive && v.State != domain.VersionWaiting {
			return invalid("corrects", "not_the_version_before")
		}
		// Every version of the chain of corrections, and the one before it: a space may have reached any of them.
		first := corrects
		for v.Corrects != 0 {
			first = v.Corrects
			if v, err = versionOf(t, first); err != nil {
				return err
			}
		}
		ends = nil
		for end := first - 1; end < n; end++ {
			ends = append(ends, end)
		}
		// Where the chain begins with version 1, a new space begins with this one, under the rules of a first version.
		if first == 1 {
			if err := g.Files.Check(ctx, t.For, slices.Clone(steps)); err != nil {
				return err
			}
		}
	}
	for i, end := range ends {
		before, err := g.path(ctx, t, end)
		if err != nil {
			return err
		}
		if err := g.Files.CheckNext(ctx, before, steps, i == 0); err != nil {
			return err
		}
	}
	return nil
}

// AddVersion makes a draft, the version after the last. A template has one draft at a time.
func (g *Gate) AddVersion(ctx context.Context, c credential.Caller, id string, steps []domain.Step, corrects int) (domain.TemplateVersion, error) {
	var none domain.TemplateVersion
	t, err := g.template(ctx, id)
	if err != nil {
		return none, err
	}
	if name, ok := once.Found(ctx); ok {
		// An earlier run of this request made it and broke off.
		var n int
		if _, err := fmt.Sscanf(strings.TrimPrefix(name, id), "/%d/", &n); err != nil {
			return none, errs.New("internal_error")
		}
		return versionOf(t, n)
	}
	if _, there := inState(t, domain.VersionDraft); there {
		return none, invalid("version", "draft_there")
	}
	n := t.Versions[len(t.Versions)-1].Version + 1
	if err := g.checkSteps(ctx, t, n, corrects, steps); err != nil {
		return none, err
	}
	v := domain.TemplateVersion{Version: n, State: domain.VersionDraft, MadeBy: actorOf(c).ID, MadeAt: g.Clock.Now(), Steps: steps, Corrects: corrects}
	if v.Revision, err = domain.RevisionOf(steps, corrects); err != nil {
		return none, err
	}
	done, err := g.Templates.AddVersion(ctx, id, v, fmt.Sprintf("%s/%d/%s", id, n, ids.New("run")))
	if err == nil && !done {
		err = invalid("version", "draft_there")
	}
	if err != nil {
		return none, err
	}
	g.audit(ctx, actorOf(c), versionKind, id)
	return v, nil
}

// stale is the refusal of a writer that has read another revision than the one that is stored.
func stale(now string) error { return errs.New("version_conflict", map[string]any{"revision": now}) }

// lost says why nothing was written for a writer that named a revision: the version holds something else now.
func (g *Gate) lost(ctx context.Context, id string, n int, was string, else_ error) error {
	if was == "" {
		return else_
	}
	t, err := g.template(ctx, id)
	if err != nil {
		return err
	}
	if v, err := versionOf(t, n); err == nil && v.Revision != was {
		return stale(v.Revision)
	}
	return else_
}

// ChangeVersion writes the steps of a draft. No other version ever changes. was is the revision that the writer has
// read, or empty.
func (g *Gate) ChangeVersion(ctx context.Context, c credential.Caller, id string, n int, steps []domain.Step, corrects int, was string) (domain.TemplateVersion, error) {
	var none domain.TemplateVersion
	t, err := g.template(ctx, id)
	if err != nil {
		return none, err
	}
	v, err := versionOf(t, n)
	if err != nil {
		return none, err
	}
	old := was != "" && v.Revision != was
	if v.State != domain.VersionDraft {
		if old {
			return none, stale(v.Revision)
		}
		return none, invalid("version", "not_a_draft")
	}
	err = g.checkSteps(ctx, t, n, corrects, steps)
	// A change that is repeated after a lost answer finds its own work: the draft holds just what it asks for. The
	// steps are compared as they would be stored, so after the check, which fills in what is learned.
	if old && (err == nil || errs.Is(err, "invalid_request")) {
		if err == nil {
			revision, err := domain.RevisionOf(steps, corrects)
			if err != nil {
				return none, err
			}
			if revision == v.Revision {
				v.Steps, v.Corrects = steps, corrects
				return v, nil
			}
		}
		return none, stale(v.Revision)
	}
	if err != nil {
		return none, err
	}
	done, err := g.Templates.SetSteps(ctx, domain.TemplateRef{ID: id, Version: n}, steps, corrects, g.Clock.Now(), was)
	if err == nil && !done {
		err = g.lost(ctx, id, n, was, invalid("version", "not_a_draft"))
	}
	if err != nil {
		return none, err
	}
	g.audit(ctx, actorOf(c), versionKind, id)
	v.Steps, v.Corrects = steps, corrects
	if v.Revision, err = domain.RevisionOf(steps, corrects); err != nil {
		return none, err
	}
	return v, nil
}

// PublishVersion makes a draft active, or waiting while a space has not reached the active version yet. was is the
// revision that the writer has read, or empty.
func (g *Gate) PublishVersion(ctx context.Context, c credential.Caller, id string, n int, was string) (domain.TemplateVersion, error) {
	var none domain.TemplateVersion
	t, err := g.template(ctx, id)
	if err != nil {
		return none, err
	}
	v, err := versionOf(t, n)
	switch {
	case err != nil:
		return none, err
	case was != "" && v.Revision != was:
		return none, stale(v.Revision)
	case v.State == domain.VersionActive && t.For == domain.ForShared:
		return v, g.askCatchUp(ctx, id) // published by now; a repeat makes good a request that was not written
	case v.State == domain.VersionWaiting || v.State == domain.VersionActive:
		return v, nil // published by now
	case v.State != domain.VersionDraft:
		return none, invalid("version", "not_a_draft")
	}
	if v.Corrects != 0 {
		// The one it corrects may have changed its state since the draft was checked.
		old, err := versionOf(t, v.Corrects)
		if err != nil || old.State != domain.VersionActive && old.State != domain.VersionWaiting {
			return none, invalid("corrects", "not_the_version_before")
		}
	}
	steps, err := g.Templates.Steps(ctx, domain.TemplateRef{ID: id, Version: n})
	if err != nil {
		return none, err
	}
	if err := domain.CheckSteps(steps); err != nil {
		return none, err
	}
	// The release before reads neither these steps nor what a version corrects, nor the long commit of a move.
	newForm := v.Corrects != 0 || slices.ContainsFunc(steps, func(s domain.Step) bool { return s.Step == domain.StepSQL || s.Step == domain.StepMove })
	if newForm && g.WriteOld != nil && g.WriteOld(ctx) {
		return none, errs.New("upgrade_running")
	}
	// A version that corrects the waiting one takes its place.
	if w, there := inState(t, domain.VersionWaiting); there && w.Version != v.Corrects {
		return none, invalid("version", "another_waiting")
	}
	to := domain.VersionActive
	if active, there := inState(t, domain.VersionActive); there {
		behind, err := g.anyBehind(ctx, domain.TemplateRef{ID: id, Version: active.Version}, v.Corrects != 0)
		if err != nil {
			return none, err
		}
		if behind {
			to = domain.VersionWaiting
		}
	}
	done, err := g.Templates.Move(ctx, domain.TemplateRef{ID: id, Version: n}, domain.VersionDraft, to, g.Clock.Now(), was)
	if err == nil && !done {
		err = g.lost(ctx, id, n, was, invalid("version", "another_waiting"))
	}
	if err != nil {
		return none, err
	}
	g.forgetActive()
	// A correction is for spaces that are marked as failed, which nobody may open for a long time.
	if (t.For == domain.ForShared || v.Corrects != 0) && to == domain.VersionActive {
		if err := g.askCatchUp(ctx, id); err != nil {
			return none, err
		}
	}
	g.audit(ctx, actorOf(c), versionKind, id)
	t, err = g.template(ctx, id)
	if err != nil {
		return none, err
	}
	return versionOf(t, n)
}

// anyBehind says whether a space of this template has not reached the version, going by the hints of the headers. For
// a correction those that are marked as failed are not counted: it is for them.
func (g *Gate) anyBehind(ctx context.Context, ref domain.TemplateRef, correcting bool) (bool, error) {
	for place := ""; ; {
		id, next, found, err := g.Spaces.Next(ctx, g.Tenant, place)
		if err != nil || !found {
			return false, err
		}
		place = next
		h, err := space.ReadHeader(ctx, g.Spaces.Objects, id)
		// One that does not read holds back nobody: the catch-up counts it as failed.
		if errs.Is(err, "not_found") || errors.Is(err, space.ErrHeader) {
			continue
		}
		if err != nil {
			return false, err
		}
		if h.Template != nil && h.Template.ID == ref.ID && h.Template.Version < ref.Version && !(correcting && markedFailed(h)) {
			return true, nil
		}
	}
}

// TryVersion says what the version would change in a space, and commits nothing. The caller has to be one who may read
// what the space holds.
func (g *Gate) TryVersion(ctx context.Context, c credential.Caller, route, id string, n int, of string) ([]space.Planned, error) {
	t, err := g.template(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := versionOf(t, n); err != nil {
		return nil, err
	}
	steps, err := g.Templates.Steps(ctx, domain.TemplateRef{ID: id, Version: n})
	if err != nil {
		return nil, err
	}
	a, err := g.Resolve(ctx, c, of, true)
	if err != nil {
		return nil, err
	}
	if !a.CanRead() {
		return nil, forbidden()
	}
	rd, err := a.Read(ctx, Opening{Route: route})
	if err != nil {
		return nil, err
	}
	file, alter := g.Files.Version(id)
	return space.Try(ctx, rd.d.space, steps, file, alter)
}
