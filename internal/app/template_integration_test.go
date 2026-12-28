//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/rqstore"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/rq"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The statements of templates against a real rqlite.
func TestTemplates_Statements(t *testing.T) {
	s := prepare(t)
	s.migrate(t)
	tenant := envOf(s.env, "ODIN_TENANT_ID")
	table := rqstore.New(s.db, tenant).Templates()
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	steps := []domain.Step{{Step: domain.StepNote, Path: "a.md", Text: "it's <b>"}}
	make := func(name, use string, isDefault bool) domain.Template {
		return domain.Template{ID: ids.New("tpl"), Name: name, For: use, Default: isDefault, Version: 1, CreatedAt: at, UpdatedAt: at,
			Versions: []domain.TemplateVersion{{Version: 1, State: domain.VersionActive, MadeBy: "usr_x", MadeAt: at, ActivatedAt: at, Steps: steps}}}
	}
	insert := func(r domain.Template) domain.Template {
		t.Helper()
		require.NoError(t, table.Insert(t.Context(), r))
		return r
	}
	row := func(id string) domain.Template {
		t.Helper()
		got, found, err := table.Row(t.Context(), id)
		require.NoError(t, err)
		require.True(t, found)
		return got
	}
	begin := func(use, id string) (string, bool) {
		t.Helper()
		got, found, err := table.Start(t.Context(), use, id)
		require.NoError(t, err)
		if found {
			require.Equal(t, 1, got.Version)
		}
		return got.ID, got.Used
	}

	id, _ := begin("user", "")
	require.Empty(t, id)
	a := insert(make("a", "user", true))
	want := a
	want.Versions = slices.Clone(a.Versions)
	want.Versions[0].Steps = nil
	revision, err := domain.RevisionOf(steps, 0)
	require.NoError(t, err)
	want.Versions[0].Revision = revision
	require.Equal(t, want, row(a.ID))
	got, err := table.Steps(t.Context(), domain.TemplateRef{ID: a.ID, Version: 1})
	require.NoError(t, err)
	require.Equal(t, steps, got)
	_, err = table.Steps(t.Context(), domain.TemplateRef{ID: a.ID, Version: 2})
	require.Error(t, err)
	id, used := begin("user", "")
	require.Equal(t, a.ID, id)
	require.False(t, used)

	// The same statements a second time, as after an answer that was lost, change nothing.
	shared := insert(make("shared", "shared", true))
	b := insert(make("b", "user", true))
	require.NoError(t, table.Insert(t.Context(), b))
	require.EqualValues(t, 1, row(b.ID).Version)
	require.True(t, row(b.ID).Default)
	require.False(t, row(a.ID).Default)
	require.EqualValues(t, 2, row(a.ID).Version)
	require.True(t, row(shared.ID).Default)
	require.NoError(t, table.Insert(t.Context(), a))
	require.False(t, row(a.ID).Default, "what came later stays")
	require.True(t, row(b.ID).Default)

	// A name that is taken leaves the default as it was.
	require.ErrorIs(t, table.Insert(t.Context(), make("a", "user", true)), domain.ErrNameTaken)
	require.True(t, row(b.ID).Default)

	change := row(a.ID)
	change.Default, change.Version, change.UpdatedAt = true, 3, at.Add(time.Second)
	for range 2 {
		done, err := table.Update(t.Context(), change, 2)
		require.NoError(t, err)
		require.True(t, done)
	}
	require.False(t, row(b.ID).Default)
	require.EqualValues(t, 2, row(b.ID).Version)
	require.True(t, row(shared.ID).Default, "a default for users takes none from shared spaces")
	require.EqualValues(t, 1, row(shared.ID).Version)
	// One that is the default already and stays it gives way to nobody, itself included.
	change.Version, change.UpdatedAt = 4, at.Add(2*time.Second)
	done, err := table.Update(t.Context(), change, 3)
	require.NoError(t, err)
	require.True(t, done)
	require.True(t, row(a.ID).Default)
	require.EqualValues(t, 4, row(a.ID).Version)
	late := row(b.ID)
	late.Default, late.Version, late.UpdatedAt = true, 2, at.Add(time.Minute)
	done, err = table.Update(t.Context(), late, 1)
	require.NoError(t, err)
	require.False(t, done)
	require.True(t, row(a.ID).Default, "a change that comes too late takes nothing away")
	late.Version, late.Name = 3, "a"
	_, err = table.Update(t.Context(), late, 2)
	require.ErrorIs(t, err, domain.ErrNameTaken)
	require.True(t, row(a.ID).Default)

	// Use, and what it does to a removal.
	for i := range 2 {
		done, err = table.Use(t.Context(), a.ID, at.Add(time.Duration(i)*time.Hour))
		require.NoError(t, err)
		require.True(t, done)
	}
	require.Equal(t, []string{fmt.Sprint(at.UnixMilli())}, read(t, s.db, `SELECT CAST(used_at AS TEXT) FROM muninn_template
		WHERE id = '`+a.ID+`'`), "the first use is the one that is kept")
	_, used = begin("user", "")
	require.True(t, used)
	gone, err := table.Delete(t.Context(), a.ID)
	require.NoError(t, err)
	require.False(t, gone)
	require.Len(t, row(a.ID).Versions, 1)
	for range 2 {
		gone, err = table.Delete(t.Context(), b.ID)
		require.NoError(t, err)
		require.True(t, gone)
	}
	require.Empty(t, read(t, s.db, `SELECT template_id FROM muninn_template_version WHERE template_id = '`+b.ID+`'`))
	done, err = table.Use(t.Context(), b.ID, at)
	require.NoError(t, err)
	require.False(t, done)
	id, _ = begin("shared", a.ID)
	require.Empty(t, id, "one for users is none for shared spaces")

	// Of several versions a space starts from the newest that is active, in whatever order they are kept.
	many := make("many", "user", false)
	// The table holds one active version of a template, so the older ones are past.
	for i, state := range []string{domain.VersionPast, domain.VersionActive, domain.VersionDraft} {
		many.Versions = append(many.Versions, many.Versions[0])
		many.Versions[i+1].Version, many.Versions[i+1].State = i+2, state
	}
	many.Versions[0].State = domain.VersionPast
	insert(many)
	start, found, err := table.Start(t.Context(), "user", many.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, domain.TemplateRef{ID: many.ID, Version: 3}, start.TemplateRef)

	// Another tenant finds nothing and takes nothing.
	other := rqstore.New(s.db, ids.New("tnt")).Templates()
	_, found, err = other.Row(t.Context(), shared.ID)
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = other.Start(t.Context(), "shared", shared.ID)
	require.NoError(t, err)
	require.False(t, found)
	_, err = other.Steps(t.Context(), domain.TemplateRef{ID: shared.ID, Version: 1})
	require.Error(t, err)
	done, err = other.Use(t.Context(), shared.ID, at)
	require.NoError(t, err)
	require.False(t, done)
	steal := row(shared.ID)
	steal.Name, steal.Version = "stolen", 2
	done, err = other.Update(t.Context(), steal, 1)
	require.NoError(t, err)
	require.False(t, done)
	_, err = other.Delete(t.Context(), shared.ID)
	require.NoError(t, err)
	require.Equal(t, "shared", row(shared.ID).Name)

	for i := len([]string{"a", "shared", "many"}); i < domain.MaxTemplates; i++ {
		insert(make(fmt.Sprint(i), "user", false))
	}
	more := make("one more", "user", true)
	require.ErrorIs(t, table.Insert(t.Context(), more), domain.ErrTooMany)
	require.True(t, row(a.ID).Default)
	require.Empty(t, read(t, s.db, `SELECT template_id FROM muninn_template_version WHERE template_id = '`+more.ID+`'`),
		"what is refused leaves no version behind")
	require.NoError(t, other.Insert(t.Context(), make("theirs", "user", false)), "the templates of another tenant do not count")
	all, err := table.List(t.Context())
	require.NoError(t, err)
	require.Len(t, all, domain.MaxTemplates)
}

// Two copies of `store` and one of `data` against the real stores: templates are made at once, and the first look of
// a user reaches all copies at once.
func TestTemplates_WholeProgram(t *testing.T) {
	s := prepare(t)
	stack := testkit.Stack(t)
	store := stack.Cache()
	issuer := testkit.NewIssuer(t, store, clock.System{})
	tenant := envOf(s.env, "ODIN_TENANT_ID")
	issuer.Tenant, stack.Tenant = tenant, tenant
	key, err := sealer.OpenWithTokenFile(stack.Var("ODIN_KEYSERVICE_URL"), stack.KeyServiceTokenFile(), stack.Name())
	require.NoError(t, err)
	secret, err := key.Seal(t.Context(), "odin-muninn-settings", []byte(stack.Var("DEV_OBJECT_STORE_SECRET_KEY")),
		"settings/odin.resource.object_store.secret_key")
	require.NoError(t, err)
	entry := map[string]any{}
	for name, v := range map[string]any{"endpoint": stack.Var("DEV_OBJECT_STORE_ENDPOINT"),
		"region": stack.Var("DEV_OBJECT_STORE_REGION"), "bucket": stack.Var("DEV_OBJECT_STORE_BUCKET"),
		"access_key": stack.Var("DEV_OBJECT_STORE_ACCESS_KEY"), "secret_key": map[string]any{"sealed": secret},
		"path_style": true, "conditional_writes": true} {
		entry["odin.resource.object_store."+name] = map[string]any{"value": v, "version": 1}
	}
	setEntry(t, store, cache.Key("odin", "settings", product), map[string]any{"v": 1, "values": entry})
	before, user := ids.New("usr"), ids.New("usr")
	issuer.User(t, before, nil)
	issuer.User(t, user, nil)
	objects := stack.Blob(product)
	made := []string{before, user}
	t.Cleanup(func() {
		page, err := objects.List(context.Background(), "", "")
		require.NoError(t, err)
		for _, o := range page {
			require.NoError(t, objects.Delete(context.Background(), o.Key))
		}
		for _, id := range made {
			require.NoError(t, store.Del(context.Background(), testkit.UserEntry(id)))
			for _, k := range []string{"head", "size", "shared"} {
				require.NoError(t, store.Del(context.Background(), cache.Key(product, k, id)))
			}
		}
	})
	s.env = append(s.env, "ODIN_BASE_URL="+issuer.Base)
	s.migrate(t)
	var places []string
	var logs []*syncBuffer
	for _, service := range []string{"store", "store", "data"} {
		one := *s
		place := freeAddress(t)
		one.env = append(slices.Clone(s.env), "MUNINN_WORK_DIR="+t.TempDir(), "ODIN_HTTP_ADDR="+place, "ODIN_INTERNAL_ADDR="+freeAddress(t))
		logs = append(logs, start(t, &one, service))
		places = append(places, place)
	}
	call := func(place int, method, path, token, body string, headers ...string) (int, map[string]any, error) {
		req, err := http.NewRequest(method, "http://"+places[place]+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		var out map[string]any
		if err == nil && len(b) > 0 {
			err = json.Unmarshal(b, &out)
		}
		return res.StatusCode, out, err
	}
	ask := func(want, place int, method, path, token, body string, headers ...string) map[string]any {
		t.Helper()
		status, out, err := call(place, method, path, token, body, headers...)
		require.NoError(t, err)
		require.Equal(t, want, status, "%v\n%s", out, logs[place])
		return out
	}
	admin := issuer.Token(t, map[string]any{"sub": ids.New("usr"), "role": "admin"})
	token := func(user string) string { return issuer.Token(t, map[string]any{"sub": user}) }
	const templates = "/muninn/v1/admin/templates"
	const items = `[{"path":"inbox","folder":true},{"path":"notes/secretword.md","note":"secretword"},
		{"path":"data/main.db","table":["CREATE TABLE secretword (a)","INSERT INTO secretword VALUES (1)"]},{"path":"docs","collection":{"dimension":3}}]`

	require.EqualValues(t, 0, ask(200, 0, "GET", "/muninn/v1/spaces/me", token(before), "")["head"])

	// The same request with one key to both copies at once: one template, whoever does it.
	body := `{"name":"safe","for":"user","is_default":true,"items":` + items + `}`
	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i := range statuses {
		wg.Go(func() {
			var err error
			if statuses[i], _, err = call(i, "POST", templates, admin, body, "Idempotency-Key", "k"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.Contains(t, [][]int{{201, 201}, {201, 409}, {409, 201}}, statuses)
	id := ask(201, 1, "POST", templates, admin, body, "Idempotency-Key", "k")["id"].(string)
	require.Len(t, ask(200, 0, "GET", templates, admin, "")["templates"], 1)
	refusal := ask(400, 0, "POST", templates, admin, `{"name":"bad","for":"user","items":[{"path":"a.db","table":["ATTACH 'secretword' AS x"]}]}`)
	require.Equal(t, map[string]any{"step": 0.0, "reason": "not_allowed", "statement": 0.0}, refusal["error"].(map[string]any)["details"])

	// The first look of one user, twelve times at once over three processes.
	mine := token(user)
	for i := range 12 {
		wg.Go(func() {
			method, path, body := "GET", "/muninn/v1/spaces/me", ""
			if i%3 == 2 {
				method, path, body = "POST", "/muninn/v1/spaces/me/sql/query", `{"file":"data/main.db","sql":"SELECT a FROM secretword"}`
			}
			status, out, err := call(i%3, method, path, mine, body)
			if err != nil || status != 200 {
				t.Errorf("%d %v %v", status, out, err)
			} else if i%3 != 2 && (out["head"] != 1.0 || out["files"] != 4.0) {
				t.Errorf("%v", out)
			}
		})
	}
	wg.Wait()
	require.Equal(t, map[string]any{"id": id, "version": 1.0}, ask(200, 1, "GET", "/muninn/v1/spaces/me", mine, "")["template"])
	changes := ask(200, 0, "GET", "/muninn/v1/spaces/me/changes", mine, "")["commits"].([]any)
	require.Len(t, changes, 1)
	require.Equal(t, "muninn", changes[0].(map[string]any)["author"])
	require.EqualValues(t, 0, ask(200, 1, "GET", "/muninn/v1/spaces/me", token(before), "")["head"], "a space that was there stays as it is")

	got := ask(409, 1, "DELETE", templates+"/"+id, admin, "")
	require.Equal(t, "in_use", got["error"].(map[string]any)["code"])
	team := ask(201, 0, "POST", templates, admin, `{"name":"team","for":"shared","items":`+items+`}`)["id"].(string)
	row := ask(201, 1, "POST", "/muninn/v1/admin/shared", admin, `{"name":"docs","read":"all_users","template_id":"`+team+`"}`)
	made = append(made, row["id"].(string))
	require.Equal(t, team, ask(200, 0, "GET", "/muninn/v1/admin/shared/"+made[2], admin, "")["template_id"])
	require.Len(t, ask(200, 0, "GET", "/muninn/v1/spaces/"+made[2]+"/files", mine, "")["files"], 4)
	ask(409, 0, "DELETE", templates+"/"+team, admin, "")

	// What the store keeps is encrypted, and no process wrote a word of the template to its log.
	page, err := objects.List(t.Context(), "", "")
	require.NoError(t, err)
	require.NotEmpty(t, page)
	for _, o := range page {
		r, err := objects.Get(t.Context(), o.Key)
		require.NoError(t, err)
		b, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		require.NotContains(t, o.Key+string(b), "secretword")
	}
	for _, l := range logs {
		require.NotContains(t, l.String(), "secretword")
		require.NotContains(t, l.String(), "ATTACH")
	}
}

// The statements of the versions against a real rqlite: one draft, one waiting and one active at a time, what a
// correction takes the place of, and the counts.
func TestTemplateVersions_Statements(t *testing.T) {
	s := prepare(t)
	s.migrate(t)
	table := rqstore.New(s.db, envOf(s.env, "ODIN_TENANT_ID")).Templates()
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	note := func(p string) []domain.Step { return []domain.Step{{Step: domain.StepNote, Path: p, Text: "x"}} }
	id := ids.New("tpl")
	require.NoError(t, table.Insert(t.Context(), domain.Template{ID: id, Name: "v", For: "user", Version: 1, CreatedAt: at, UpdatedAt: at,
		Versions: []domain.TemplateVersion{{Version: 1, State: domain.VersionActive, MadeBy: "usr_x", MadeAt: at, ActivatedAt: at, Steps: note("a.md")}}}))
	states := func() (out []string) {
		t.Helper()
		got, found, err := table.Row(t.Context(), id)
		require.NoError(t, err)
		require.True(t, found)
		for _, v := range got.Versions {
			out = append(out, v.State)
		}
		return out
	}
	ref := func(v int) domain.TemplateRef { return domain.TemplateRef{ID: id, Version: v} }
	add := func(v, corrects int) bool {
		t.Helper()
		made, err := table.AddVersion(t.Context(), id, domain.TemplateVersion{Version: v, State: domain.VersionDraft, MadeBy: "usr_x",
			MadeAt: at, Steps: note("b.md"), Corrects: corrects}, "")
		require.NoError(t, err)
		return made
	}
	move := func(v int, from, to string) bool {
		t.Helper()
		moved, err := table.Move(t.Context(), ref(v), from, to, at, "")
		require.NoError(t, err)
		return moved
	}

	require.True(t, add(2, 0))
	require.False(t, add(3, 0), "one draft")
	set, err := table.SetSteps(t.Context(), ref(2), note("c.md"), 0, at, "")
	require.NoError(t, err)
	require.True(t, set)
	require.True(t, move(2, domain.VersionDraft, domain.VersionWaiting))
	set, err = table.SetSteps(t.Context(), ref(2), note("d.md"), 0, at, "")
	require.NoError(t, err)
	require.False(t, set, "only a draft")
	require.True(t, add(3, 0))
	require.False(t, move(3, domain.VersionDraft, domain.VersionWaiting), "one waiting")
	require.Equal(t, []string{"active", "waiting", "draft"}, states())
	set, err = table.SetSteps(t.Context(), ref(3), note("e.md"), 2, at, "")
	require.NoError(t, err)
	require.True(t, set)
	// With a revision the comparison is part of the write.
	read, err := domain.RevisionOf(note("e.md"), 2)
	require.NoError(t, err)
	set, err = table.SetSteps(t.Context(), ref(3), note("f.md"), 2, at, "0000000000000000")
	require.NoError(t, err)
	require.False(t, set)
	moved, err := table.Move(t.Context(), ref(3), domain.VersionDraft, domain.VersionWaiting, at, "0000000000000000")
	require.NoError(t, err)
	require.False(t, moved)
	set, err = table.SetSteps(t.Context(), ref(3), note("e.md"), 2, at, read)
	require.NoError(t, err)
	require.True(t, set)
	require.True(t, move(3, domain.VersionDraft, domain.VersionWaiting), "the one it corrects gives way")
	require.Equal(t, []string{"active", "past", "waiting"}, states())
	require.True(t, move(3, domain.VersionWaiting, domain.VersionActive))
	require.Equal(t, []string{"past", "past", "active"}, states())
	require.NoError(t, table.Count(t.Context(), ref(3), 7, 2))
	got, _, err := table.Row(t.Context(), id)
	require.NoError(t, err)
	v := got.Versions[2]
	require.Equal(t, []any{2, int64(7), int64(2), at}, []any{v.Corrects, v.SpacesDone, v.SpacesFailed, v.ActivatedAt})
	require.True(t, add(4, 3))
	require.True(t, move(4, domain.VersionDraft, domain.VersionActive))
	require.Equal(t, []string{"past", "past", "past", "active"}, states())
}

// The comparison with the revision is part of the write: a draft that changes between the reading and the statement is
// not written over, published, or put in the place of the waiting version.
func TestTemplateVersions_ChangedBeforeTheStatement(t *testing.T) {
	s := prepare(t)
	s.migrate(t)
	tenant := envOf(s.env, "ODIN_TENANT_ID")
	table := rqstore.New(s.db, tenant).Templates()

	// A way to rqlite that runs what meanwhile holds before the next statements that write.
	node, _, _ := strings.Cut(envOf(s.env, "ODIN_MUNINN_DB_URL"), ",")
	target, err := url.Parse(strings.TrimRight(strings.TrimSpace(node), "/"))
	require.NoError(t, err)
	var meanwhile atomic.Pointer[func()]
	forward := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: target.Scheme, Host: target.Host, Path: target.Path})
	way := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f := meanwhile.Load(); f != nil && strings.HasSuffix(r.URL.Path, "/db/execute") && meanwhile.CompareAndSwap(f, nil) {
			(*f)()
		}
		forward.ServeHTTP(w, r)
	}))
	defer way.Close()
	through, err := url.Parse(way.URL)
	require.NoError(t, err)
	through.User = target.User
	db, err := rq.Open(through.String())
	require.NoError(t, err)
	late := rqstore.New(db, tenant).Templates()

	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	note := func(p string) []domain.Step { return []domain.Step{{Step: domain.StepNote, Path: p, Text: "x"}} }
	id := ids.New("tpl")
	require.NoError(t, table.Insert(t.Context(), domain.Template{ID: id, Name: "w", For: "user", Version: 1, CreatedAt: at, UpdatedAt: at,
		Versions: []domain.TemplateVersion{{Version: 1, State: domain.VersionActive, MadeBy: "usr_x", MadeAt: at, ActivatedAt: at, Steps: note("a.md")}}}))
	ref := func(v int) domain.TemplateRef { return domain.TemplateRef{ID: id, Version: v} }
	holds := func(want []string, v int, p string) {
		t.Helper()
		got, found, err := table.Row(t.Context(), id)
		require.NoError(t, err)
		require.True(t, found)
		var states []string
		for _, x := range got.Versions {
			states = append(states, x.State)
		}
		require.Equal(t, want, states)
		steps, err := table.Steps(t.Context(), ref(v))
		require.NoError(t, err)
		require.Equal(t, note(p), steps)
	}
	add := func(v, corrects int) {
		t.Helper()
		made, err := table.AddVersion(t.Context(), id, domain.TemplateVersion{Version: v, State: domain.VersionDraft, MadeBy: "usr_x",
			MadeAt: at, Steps: note("b.md"), Corrects: corrects}, "")
		require.NoError(t, err)
		require.True(t, made)
	}
	// changing has the draft v take the steps p, and then moves it to then, if one is named.
	changing := func(v, corrects int, p, then string) {
		f := func() {
			done, err := table.SetSteps(context.Background(), ref(v), note(p), corrects, at, "")
			assert.NoError(t, err)
			assert.True(t, done)
			if then != "" {
				done, err = table.Move(context.Background(), ref(v), domain.VersionDraft, then, at, "")
				assert.NoError(t, err)
				assert.True(t, done)
			}
		}
		meanwhile.Store(&f)
	}
	revision := func(p string, corrects int) string {
		t.Helper()
		out, err := domain.RevisionOf(note(p), corrects)
		require.NoError(t, err)
		return out
	}

	add(2, 0)
	changing(2, 0, "c.md", "")
	set, err := late.SetSteps(t.Context(), ref(2), note("mine.md"), 0, at, revision("b.md", 0))
	require.NoError(t, err)
	require.Nil(t, meanwhile.Load())
	require.False(t, set)
	holds([]string{"active", "draft"}, 2, "c.md")

	changing(2, 0, "d.md", "")
	moved, err := late.Move(t.Context(), ref(2), domain.VersionDraft, domain.VersionActive, at, revision("c.md", 0))
	require.NoError(t, err)
	require.False(t, moved)
	holds([]string{"active", "draft"}, 2, "d.md")

	// Also when the other writer has published it since: the state is the one asked for, and the text is not.
	changing(2, 0, "e.md", domain.VersionWaiting)
	moved, err = late.Move(t.Context(), ref(2), domain.VersionDraft, domain.VersionWaiting, at, revision("d.md", 0))
	require.NoError(t, err)
	require.False(t, moved)
	holds([]string{"active", "waiting"}, 2, "e.md")

	// A draft that corrects the waiting version: that one stays waiting.
	add(3, 2)
	changing(3, 2, "f.md", "")
	moved, err = late.Move(t.Context(), ref(3), domain.VersionDraft, domain.VersionActive, at, revision("b.md", 2))
	require.NoError(t, err)
	require.False(t, moved)
	holds([]string{"active", "waiting", "draft"}, 3, "f.md")
}
