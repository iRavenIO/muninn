package who

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// hidden stands in what a template holds and nobody else may read.
const hidden = "secretword"

var start = []domain.Step{
	{Step: domain.StepFolder, Path: "inbox"},
	{Step: domain.StepNote, Path: "notes/" + hidden + ".md", Text: hidden},
	{Step: domain.StepTable, Path: "data/main.db", Statements: []string{"CREATE TABLE " + hidden + " (a)"}},
	{Step: domain.StepCollection, Path: "docs", Dimension: 3},
}

func p[T any](v T) *T { return &v }

func request(name, use string, isDefault bool) domain.TemplateRequest {
	return domain.TemplateRequest{Name: &name, For: use, Default: &isDefault, Steps: start}
}

func (w *world) template(name, use string, isDefault bool) domain.Template {
	w.t.Helper()
	t, err := w.gate().AddTemplate(w.t.Context(), member("admin"), request(name, use, isDefault))
	require.NoError(w.t, err)
	return t
}

// holds gives the paths of the caller's own space and the version of the template it has.
func (w *world) holds(g *Gate, c credential.Caller, ref string) ([]string, domain.TemplateRef) {
	w.t.Helper()
	r, err := open(g, c, ref, Opening{Route: route, Whole: true})
	require.NoError(w.t, err)
	st, err := r.State(w.t.Context())
	require.NoError(w.t, err)
	paths := []string{}
	for _, f := range st.Files {
		paths = append(paths, f.Path)
	}
	slices.Sort(paths)
	return paths, st.Template
}

var made = []string{"data/main.db", "docs.vec/collection.json", "inbox/.keep", "notes/" + hidden + ".md"}

func (w *world) headerOf(owner string) space.Header {
	w.t.Helper()
	id, err := space.NewID(w.tenant, owner)
	require.NoError(w.t, err)
	h, err := space.ReadHeader(w.t.Context(), w.mem, id)
	require.NoError(w.t, err)
	return h
}

func TestNewSpace_StartsFromNewestActiveDefault(t *testing.T) {
	w := newWorld(t)
	before := w.user()
	paths, has := w.holds(w.gate(), signedIn(before), "me")
	require.Empty(t, paths, "the built-in default is empty")
	require.Zero(t, has)

	w.template("others", domain.ForUser, false)
	w.template("shared", domain.ForShared, true)
	first := w.template("first", domain.ForUser, true)
	u := w.user()
	w.queue = testkit.Queue(w.tenant, w.clock)
	paths, has = w.holds(w.gate(), signedIn(u), "me")
	require.Equal(t, made, paths)
	require.Equal(t, domain.TemplateRef{ID: first.ID, Version: 1}, has)
	require.Equal(t, &space.Template{ID: first.ID, Version: 1}, w.headerOf(u).Template)
	sent := w.queue.Sent(spaceCreated)
	require.Len(t, sent, 1)
	require.JSONEq(t, `{"space":"`+u+`"}`, string(sent[0].Data))
	w.holds(w.gate(), signedIn(u), "me")
	require.Len(t, w.queue.Sent(spaceCreated), 1)

	// Another default is for those who come later.
	second, err := w.gate().ChangeTemplate(t.Context(), member("admin"), w.only("others"), domain.TemplateRequest{Version: 1, Default: p(true)})
	require.NoError(t, err)
	_, has = w.holds(w.gate(), signedIn(w.user()), "me")
	require.Equal(t, second.ID, has.ID)
	for c, want := range map[string]string{u: first.ID, before: ""} {
		_, has = w.holds(w.gate(), signedIn(c), "me")
		require.Equal(t, want, has.ID)
	}
}

// only gives the id of the template of a name.
func (w *world) only(name string) string {
	w.t.Helper()
	all, err := w.gate().TemplateList(w.t.Context())
	require.NoError(w.t, err)
	for _, x := range all {
		if x.Name == name {
			return x.ID
		}
	}
	w.t.Fatal("no template of this name")
	return ""
}

// Whoever may open a user's own space for them may be the first to do so, and nobody else begins one.
func TestNewSpace_WhoMakesIt(t *testing.T) {
	w := newWorld(t)
	w.template("first", domain.ForUser, true)
	for name, c := range map[string]func(u string) credential.Caller{
		"the user":        func(u string) credential.Caller { return signedIn(u) },
		"an application":  func(u string) credential.Caller { return app(u, "muninn.user") },
		"their own key":   func(u string) credential.Caller { return ownKey(u, "muninn.user") },
		"a key for users": func(u string) credential.Caller { return actingKey(u, "muninn.user") },
	} {
		paths, _ := w.holds(w.gate(), c(w.user()), "me")
		require.Equal(t, made, paths, name)
	}
	u := w.user()
	for name, c := range map[string]credential.Caller{"an owner": member("owner"), "an application without the scope": app(u),
		"another user": signedIn(w.user()), "a key of the installation": installationKey("muninn.shared.read", "muninn.config.write")} {
		_, err := w.gate().Resolve(t.Context(), c, u, true)
		require.Equal(t, "space_not_found", code(err), name)
	}
	require.Empty(t, w.mem.under("/"+u+"/"))
}

func TestNewSpace_EightCopiesAtOnce(t *testing.T) {
	w := newWorld(t)
	tpl := w.template("first", domain.ForUser, true)
	u := w.user()
	var wg sync.WaitGroup
	for range 8 {
		g := w.gate()
		wg.Go(func() {
			a, err := g.Resolve(context.Background(), signedIn(u), "me", true)
			if err != nil {
				t.Error(err)
				return
			}
			n, err := a.Numbers(context.Background())
			if err != nil || n.Files != len(made) || n.Template.ID != tpl.ID {
				t.Errorf("%v %+v", err, n)
			}
		})
	}
	wg.Wait()
	require.Len(t, w.mem.under("/log/"), 1)
	require.Len(t, w.queue.Sent(spaceCreated), 1)
}

// A space that was begun and not finished is seen by nobody. Its owner's next look finishes it from what is the
// default then, and the header says from then on what the commits do.
func TestNewSpace_BrokenBetween(t *testing.T) {
	w := newWorld(t)
	first := w.template("first", domain.ForUser, true)
	u := w.user()
	for _, broken := range []string{"/v/", "/log/"} {
		w.mem.failPut = broken
		_, err := w.gate().Resolve(t.Context(), signedIn(u), "me", true)
		require.Equal(t, "store_unavailable", code(err))
		require.NotNil(t, w.headerOf(u).Template)
		require.Empty(t, w.mem.under("/log/"))
		require.Empty(t, w.queue.Sent(spaceCreated))
		for _, content := range []bool{true, false} {
			_, err = w.gate().Resolve(t.Context(), member("owner"), u, content)
			require.Equal(t, "space_not_found", code(err))
		}
	}
	w.mem.failPut = ""
	second := w.template("second", domain.ForUser, true)
	paths, has := w.holds(w.gate(), signedIn(u), "me")
	require.Equal(t, made, paths)
	require.Equal(t, second.ID, has.ID)
	require.Equal(t, second.ID, w.headerOf(u).Template.ID)
	require.NotEqual(t, first.ID, second.ID)
	require.Len(t, w.queue.Sent(spaceCreated), 1)
	_, err := w.gate().Resolve(t.Context(), member("owner"), u, true)
	require.NoError(t, err)

	// A user who is gone by now gets nothing finished.
	gone := w.user()
	w.mem.failPut = "/log/"
	_, err = w.gate().Resolve(t.Context(), signedIn(gone), "me", true)
	require.Error(t, err)
	w.mem.failPut = ""
	delete(w.users.m, gone)
	_, err = w.gate().Resolve(t.Context(), signedIn(gone), "me", true)
	require.Equal(t, "space_not_found", code(err))
	require.Empty(t, w.mem.under("/"+gone+"/log/"))
}

// Without the table nobody knows what a new space starts with: none is made, and those that are there open.
func TestNewSpace_NoLeader(t *testing.T) {
	w := newWorld(t)
	w.template("first", domain.ForUser, true)
	old, u := w.user(), w.user()
	w.holds(w.gate(), signedIn(old), "me")
	w.templates.SetDown(true)
	_, err := w.gate().Resolve(t.Context(), signedIn(u), "me", true)
	require.Equal(t, "store_unavailable", code(err))
	require.Empty(t, w.mem.under("/"+u+"/"))
	paths, _ := w.holds(w.gate(), signedIn(old), "me")
	require.Equal(t, made, paths)
}

// A template is deleted in the moment between the look at it and its use: the space is made from what there is then.
func TestNewSpace_TemplateDeletedMeanwhile(t *testing.T) {
	w := newWorld(t)
	first := w.template("first", domain.ForUser, true)
	var once sync.Once
	w.templates.Before = func(call string) {
		if call == "use" {
			once.Do(func() { require.NoError(t, w.gate().RemoveTemplate(t.Context(), member("admin"), first.ID)) })
		}
	}
	u := w.user()
	paths, _ := w.holds(w.gate(), signedIn(u), "me")
	require.Empty(t, paths)
	require.Nil(t, w.headerOf(u).Template)
}

func captured(t *testing.T) *bytes.Buffer {
	var log bytes.Buffer
	logx.Setup(&log, "store", false)
	t.Cleanup(func() { logx.Setup(os.Stdout, "", false) })
	return &log
}

// What is wrong with a template is the members' to know: the user is told that something is wrong, and nothing of
// the template is in the answer, the log or an event.
func TestNewSpace_TemplateThatFails_SaysNothing(t *testing.T) {
	w := newWorld(t)
	tpl := w.template("first", domain.ForUser, true)
	log := captured(t)
	u, g := w.user(), w.gate()
	for _, fault := range []error{errs.New("sql_refused", map[string]any{"reason": "wrong", "statement": 0}), errs.New("sql_timeout"),
		errs.New("space_full"), fmt.Errorf("a fault with the word %s", hidden)} {
		log.Reset()
		w.templates.SetFault(fault)
		_, err := g.Resolve(t.Context(), signedIn(u), "me", true)
		var e *errs.Error
		require.ErrorAs(t, err, &e)
		require.Equal(t, "space_not_made", e.Code)
		require.Empty(t, e.Details)
		require.Contains(t, log.String(), "muninn.template.not_applied")
		require.Contains(t, log.String(), tpl.ID)
	}
	busy := errs.New("store_unavailable", map[string]any{"reason": "busy"})
	w.templates.SetFault(busy)
	_, err := g.Resolve(t.Context(), signedIn(u), "me", true)
	require.ErrorIs(t, err, busy)
	require.Empty(t, w.mem.under("/log/"))
	w.templates.SetFault(nil)
	w.holds(g, signedIn(u), "me")

	require.NoError(t, w.gate().RemoveTemplate(t.Context(), member("admin"), w.template("second", domain.ForUser, false).ID))
	require.NotContains(t, log.String(), hidden)
	for _, subject := range []string{spaceCreated, configChanged, "odin.muninn.space.changed", raised, cleared} {
		sent := w.queue.Sent(subject)
		require.NotEmpty(t, sent, subject)
		for _, m := range sent {
			require.NotContains(t, string(m.Data), hidden)
			require.NotContains(t, string(m.Data), "second")
		}
	}
	for name, b := range w.mem.objects {
		require.NotContains(t, name+string(b), hidden)
	}
}

func TestTemplate_Add(t *testing.T) {
	w := newWorld(t)
	c := member("admin")
	got, err := w.gate().AddTemplate(t.Context(), c, request("  first ", domain.ForUser, true))
	require.NoError(t, err)
	now := w.clock.Now()
	require.True(t, ids.Valid(got.ID, "tpl"))
	revision, err := domain.RevisionOf(start, 0)
	require.NoError(t, err)
	require.Equal(t, domain.Template{ID: got.ID, Name: "first", For: domain.ForUser, Default: true, Version: 1, CreatedAt: now, UpdatedAt: now,
		Versions: []domain.TemplateVersion{{Version: 1, State: domain.VersionActive, MadeBy: c.User, MadeAt: now, ActivatedAt: now, Steps: start,
			Revision: revision}}}, got)
	sent := w.queue.Sent(configChanged)
	require.Len(t, sent, 1)
	require.JSONEq(t, `{"kind":"template","id":"`+got.ID+`","by":"`+c.User+`"}`, string(sent[0].Data))

	for name, c := range map[string]struct {
		field, reason string
		r             domain.TemplateRequest
	}{
		"no name":      {"name", "missing", domain.TemplateRequest{For: domain.ForUser}},
		"empty name":   {"name", "not_a_name", request(" ", domain.ForUser, false)},
		"long name":    {"name", "not_a_name", request(strings.Repeat("x", 101), domain.ForUser, false)},
		"control":      {"name", "not_a_name", request("a\nb", domain.ForUser, false)},
		"for nobody":   {"for", "user_or_shared", request("x", "", false)},
		"for somebody": {"for", "user_or_shared", request("x", "members", false)},
	} {
		_, err := w.gate().AddTemplate(t.Context(), member("admin"), c.r)
		require.Equal(t, map[string]any{"field": c.field, "reason": c.reason}, refused(t, err, "invalid_request"), name)
	}
	bad := request("x", domain.ForUser, true)
	bad.Steps = []domain.Step{{Step: domain.StepNote, Path: "../" + hidden + ".md"}}
	_, err = w.gate().AddTemplate(t.Context(), member("admin"), bad)
	require.Equal(t, map[string]any{"step": 0, "reason": "dot_part"}, refused(t, err, "invalid_request"))
	_, err = w.gate().AddTemplate(t.Context(), member("admin"), request("first", domain.ForUser, true))
	require.Equal(t, map[string]any{"field": "name", "reason": "taken"}, refused(t, err, "version_conflict"))
	one, err := w.gate().TemplateOne(t.Context(), got.ID)
	require.NoError(t, err)
	require.True(t, one.Default, "what was refused changed nothing")
	require.Equal(t, start, one.Versions[0].Steps)
	all, err := w.gate().TemplateList(t.Context())
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Nil(t, all[0].Versions[0].Steps)

	for i := 1; i < domain.MaxTemplates; i++ {
		w.template(fmt.Sprint(i), domain.ForShared, false)
	}
	_, err = w.gate().AddTemplate(t.Context(), member("admin"), request("one more", domain.ForUser, false))
	require.Equal(t, map[string]any{"reason": "too_many", "max": domain.MaxTemplates}, refused(t, err, "invalid_request"))
}

func TestTemplate_Change(t *testing.T) {
	w := newWorld(t)
	a, b := w.template("a", domain.ForUser, true), w.template("b", domain.ForUser, false)
	other := w.template("other", domain.ForShared, true)
	change := func(id string, r domain.TemplateRequest) (domain.Template, error) {
		return w.gate().ChangeTemplate(t.Context(), member("admin"), id, r)
	}
	w.clock.Add(time.Minute)
	got, err := change(b.ID, domain.TemplateRequest{Version: 1, Default: p(true)})
	require.NoError(t, err)
	require.True(t, got.Default)
	require.EqualValues(t, 2, got.Version)
	require.Equal(t, w.clock.Now(), got.UpdatedAt)
	require.Equal(t, "b", got.Name)
	require.Equal(t, start, mustOne(t, w, b.ID).Versions[0].Steps, "a version never changes")
	old := mustOne(t, w, a.ID)
	require.False(t, old.Default)
	require.EqualValues(t, 2, old.Version, "who read it before does not write over this")
	require.True(t, mustOne(t, w, other.ID).Default, "each kind of space has a default of its own")

	_, err = change(a.ID, domain.TemplateRequest{Version: 1, Name: p("c")})
	require.Equal(t, map[string]any{"version": int64(2)}, refused(t, err, "version_conflict"))
	_, err = change(a.ID, domain.TemplateRequest{Version: 2, Name: p("b")})
	require.Equal(t, "taken", refused(t, err, "version_conflict")["reason"])
	_, err = change(a.ID, domain.TemplateRequest{Name: p("c")})
	require.Equal(t, "missing", refused(t, err, "invalid_request")["reason"])
	_, err = change(a.ID, domain.TemplateRequest{Version: 2, Name: p("")})
	require.Equal(t, "not_a_name", refused(t, err, "invalid_request")["reason"])
	_, err = change(ids.New("tpl"), domain.TemplateRequest{Version: 1})
	refused(t, err, "not_found")
	_, err = w.gate().TemplateOne(t.Context(), ids.New("tpl"))
	refused(t, err, "not_found")
}

func mustOne(t *testing.T, w *world, id string) domain.Template {
	t.Helper()
	got, err := w.gate().TemplateOne(t.Context(), id)
	require.NoError(t, err)
	return got
}

// Of two who change the same template at the same moment one does, and the other is told.
func TestTemplate_Change_TwoAtOnce(t *testing.T) {
	w := newWorld(t)
	a := w.template("a", domain.ForUser, false)
	var meet sync.WaitGroup
	meet.Add(2)
	w.templates.Before = func(call string) {
		if call == "update" { // both have read the row
			meet.Done()
			meet.Wait()
		}
	}
	errors := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errors {
		g := w.gate()
		wg.Go(func() {
			_, errors[i] = g.ChangeTemplate(context.Background(), member("admin"), a.ID, domain.TemplateRequest{Version: 1, Name: p(fmt.Sprint("n", i))})
		})
	}
	wg.Wait()
	codes := []string{code(errors[0]), code(errors[1])}
	require.ElementsMatch(t, []string{"", "version_conflict"}, codes)
	require.EqualValues(t, 2, mustOne(t, w, a.ID).Version)
}

func TestTemplateInUse_CannotBeDeleted(t *testing.T) {
	w := newWorld(t)
	used, unused := w.template("used", domain.ForUser, true), w.template("unused", domain.ForUser, false)
	w.holds(w.gate(), signedIn(w.user()), "me")
	remove := func(id string) error { return w.gate().RemoveTemplate(t.Context(), member("admin"), id) }
	require.Empty(t, refused(t, remove(used.ID), "in_use"))
	mustOne(t, w, used.ID)
	require.NoError(t, remove(unused.ID))
	_, err := w.gate().TemplateOne(t.Context(), unused.ID)
	refused(t, err, "not_found")
	require.NoError(t, remove(unused.ID), "it is gone, as was asked")
	require.NoError(t, remove(ids.New("tpl")))

	// Nor does another default free it: the space was made from it all the same.
	w.template("next", domain.ForUser, true)
	refused(t, remove(used.ID), "in_use")
	// One that a space is about to be made from is in use too.
	begun := w.template("begun", domain.ForUser, true)
	w.mem.failPut = "/space"
	_, err = w.gate().Resolve(t.Context(), signedIn(w.user()), "me", true)
	require.Error(t, err)
	w.mem.failPut = ""
	refused(t, remove(begun.ID), "in_use")
	// The three that were made, the default that was taken twice, and the one removal are told; the refusals are not.
	require.Len(t, w.queue.Sent(configChanged), 5)
}

func TestShared_FromATemplate(t *testing.T) {
	w := newShared(t)
	add := func(name string, tpl *string) (domain.SharedRow, error) {
		r := named(name, true, nil, nil)
		r.TemplateID = tpl
		return w.g.AddShared(t.Context(), w.admin, r)
	}
	plain, err := add("plain", nil)
	require.NoError(t, err)
	require.Empty(t, plain.TemplateID)
	usual, other := w.template("usual", domain.ForShared, true), w.template("other", domain.ForShared, false)
	personal := w.template("personal", domain.ForUser, true)
	for name, c := range map[string]struct {
		tpl  *string
		want domain.Template
	}{"by default": {nil, usual}, "named": {&other.ID, other}} {
		row, err := add(name, c.tpl)
		require.NoError(t, err)
		require.Equal(t, c.want.ID, row.TemplateID)
		require.Equal(t, c.want.ID, w.table.Held(row.ID).TemplateID)
		paths, has := w.holds(w.g, member("reader"), row.ID)
		require.Equal(t, made, paths)
		require.Equal(t, domain.TemplateRef{ID: c.want.ID, Version: 1}, has)
		refused(t, w.g.RemoveTemplate(t.Context(), w.admin, c.want.ID), "in_use")
	}
	// One that is not there and one that is for users look the same.
	missing := ids.New("tpl")
	for _, id := range []*string{&missing, &personal.ID, p(""), p("x")} {
		_, err := add("x", id)
		require.Equal(t, map[string]any{"field": "template_id", "reason": "unknown_template"}, refused(t, err, "invalid_request"))
	}
	require.NoError(t, w.g.RemoveTemplate(t.Context(), w.admin, personal.ID), "being named wrongly is no use")
	_, err = w.g.ChangeShared(t.Context(), w.admin, plain.ID, domain.SharedRequest{Version: plain.Version, TemplateID: &other.ID})
	require.Equal(t, map[string]any{"field": "template_id", "reason": "only_on_making"}, refused(t, err, "invalid_request"))
}

// The row, the header and the commit are three writes: whichever is the last, nobody reaches the space, and the same
// request or the sweep finishes it from the same template.
func TestShared_FromATemplate_BrokenBetween(t *testing.T) {
	for _, broken := range []string{"/space", "/v/", "/log/"} {
		for _, by := range []string{"the request", "the sweep"} {
			t.Run(broken+" "+by, func(t *testing.T) {
				w := newShared(t)
				usual := w.template("usual", domain.ForShared, true)
				w.mem.failPut = broken
				_, err := w.g.AddShared(t.Context(), w.admin, named("docs", true, nil, nil))
				require.Equal(t, "store_unavailable", code(err))
				w.mem.failPut = ""
				rows, err := w.table.Rows(t.Context())
				require.NoError(t, err)
				id := rows[0].ID
				require.Empty(t, w.may(member("reader"), id))
				w.clock.Add(finishAfter)
				later := w.template("later", domain.ForShared, true)
				again := named("docs", true, nil, nil)
				again.TemplateID = &later.ID
				_, err = w.g.AddShared(t.Context(), w.admin, again)
				require.Equal(t, "taken", refused(t, err, "version_conflict")["reason"], "it was begun with another")
				if by == "the sweep" {
					require.NoError(t, w.g.SweepShared(t.Context()))
				} else {
					row, err := w.g.AddShared(t.Context(), w.admin, named("docs", true, nil, nil))
					require.NoError(t, err)
					require.Equal(t, id, row.ID)
					require.Equal(t, usual.ID, row.TemplateID)
				}
				paths, has := w.holds(w.g, member("reader"), id)
				require.Equal(t, made, paths)
				require.Equal(t, usual.ID, has.ID)
			})
		}
	}
}

// The change feed says what was made, by whom, and from which version.
func TestNewSpace_InTheChangeFeed(t *testing.T) {
	w := newWorld(t)
	tpl := w.template("first", domain.ForUser, true)
	a, err := w.gate().Resolve(t.Context(), signedIn(w.user()), "me", true)
	require.NoError(t, err)
	r, err := a.Read(t.Context(), Opening{Route: route, Whole: true})
	require.NoError(t, err)
	list, err := r.Commits(t.Context(), 0, 1, 1)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "muninn", list[0].Author)
	last, err := json.Marshal(list[0].Changes[len(start)])
	require.NoError(t, err)
	require.JSONEq(t, `{"op":"template","id":"`+tpl.ID+`","version":1}`, string(last))
	st, err := r.State(t.Context())
	require.NoError(t, err)
	body, _, err := r.Open(t.Context(), st.At("notes/"+hidden+".md").ID, 1)
	require.NoError(t, err)
	b, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, hidden, string(b))
}
