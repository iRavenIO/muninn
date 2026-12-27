package store

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

const templates = "/muninn/v1/admin/templates"

const items = `[{"path":"inbox","folder":true},{"path":"notes/welcome.md","note":"Hello [[inbox]]"},
	{"path":"data/main.db","table":["CREATE TABLE contacts (name TEXT)","INSERT INTO contacts VALUES ('Ada')"]},
	{"path":"docs","collection":{"dimension":3}}]`

func TestAdminTemplates(t *testing.T) {
	w := newWorld(t)
	who, token := w.member("admin")
	made := w.do(token, "POST", templates, js(`{"name":"safe","for":"user","is_default":true,"items":`+items+`}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	row := made.json(t)
	id := row["id"].(string)
	require.True(t, ids.Valid(id, "tpl"))
	at := row["created_at"]
	version := map[string]any{"version": 1.0, "state": "active", "made_by": who, "made_at": at, "activated_at": at,
		"spaces_done": 0.0, "spaces_failed": 0.0}
	version["revision"] = row["versions"].([]any)[0].(map[string]any)["revision"]
	require.NotEmpty(t, version["revision"])
	want := map[string]any{"id": id, "name": "safe", "for": "user", "is_default": true, "in_use": false, "version": 1.0,
		"created_at": at, "updated_at": at, "versions": []any{version}}
	require.Equal(t, want, row, "what it holds is not repeated")
	got := w.do(token, "GET", templates, nil)
	require.Equal(t, 200, got.status)
	require.Equal(t, map[string]any{"templates": []any{want}}, got.json(t))

	one := w.do(token, "GET", templates+"/"+id, nil)
	require.Equal(t, 200, one.status)
	steps := one.json(t)["versions"].([]any)[0].(map[string]any)["steps"].([]any)
	require.Equal(t, []any{map[string]any{"step": "folder", "path": "inbox"},
		map[string]any{"step": "note", "path": "notes/welcome.md", "text": "Hello [[inbox]]"},
		map[string]any{"step": "table", "path": "data/main.db", "statements": []any{"CREATE TABLE contacts (name TEXT)", "INSERT INTO contacts VALUES ('Ada')"}},
		map[string]any{"step": "collection", "path": "docs", "dimension": 3.0}}, steps)

	// A user's first look makes their space from it.
	require.Equal(t, []string{"data/main.db", "docs.vec/collection.json", "inbox/.keep", "notes/welcome.md"}, paths(t, w.get(root+"/me/files")))
	require.Equal(t, "Hello [[inbox]]", string(w.get(at2("notes/welcome.md")).body))
	numbers := w.get(root + "/me").json(t)
	require.Equal(t, map[string]any{"id": id, "version": 1.0}, numbers["template"])
	require.EqualValues(t, 1, numbers["head"])
	changes := w.get(root + "/me/changes").json(t)["commits"].([]any)[0].(map[string]any)
	require.Equal(t, "muninn", changes["author"])
	list := changes["changes"].([]any)
	require.Equal(t, map[string]any{"op": "template", "template": map[string]any{"id": id, "version": 1.0}}, list[len(list)-1])

	got = w.do(token, "DELETE", templates+"/"+id, nil)
	require.Equal(t, 409, got.status)
	require.Equal(t, "in_use", got.code(t))
	require.Equal(t, true, w.do(token, "GET", templates+"/"+id, nil).json(t)["in_use"])

	got = w.do(token, "PATCH", templates+"/"+id, js(`{"version":1,"name":"other","is_default":false}`))
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, "other", got.json(t)["name"])
	require.Equal(t, false, got.json(t)["is_default"])
	require.EqualValues(t, 2, got.json(t)["version"])
	got = w.do(token, "PATCH", templates+"/"+id, js(`{"version":1,"name":"late"}`))
	require.Equal(t, 409, got.status)
	require.EqualValues(t, 2, got.detail(t, "version"))
	require.Equal(t, 404, w.do(token, "PATCH", templates+"/"+ids.New("tpl"), js(`{"version":1}`)).status)
	require.Equal(t, 404, w.do(token, "GET", templates+"/"+ids.New("tpl"), nil).status)

	// A version is not changed, and neither is what it is for: these words are not known here.
	for _, field := range []string{`"items":[]`, `"steps":[]`, `"for":"shared"`, `"versions":[]`, `"in_use":false`, `"id":"x"`} {
		got = w.do(token, "PATCH", templates+"/"+id, js(`{"version":2,`+field+`}`))
		require.Equal(t, 400, got.status, field)
	}
	unused := w.do(token, "POST", templates, js(`{"name":"unused","for":"shared","items":[]}`))
	require.Equal(t, 201, unused.status, "%s", unused.body)
	path := templates + "/" + unused.json(t)["id"].(string)
	require.Equal(t, 204, w.do(token, "DELETE", path, nil).status)
	require.Equal(t, 204, w.do(token, "DELETE", path, nil).status)
	require.Equal(t, 404, w.do(token, "GET", path, nil).status)
}

func at2(path string) string { return root + "/me/files/path:" + url.PathEscape(path) }

func TestAdminTemplates_Requests_Refused(t *testing.T) {
	w := newWorld(t)
	_, token := w.member("admin")
	post := func(body string) answer { return w.do(token, "POST", templates, js(body)) }
	for _, body := range []string{``, `nonsense`, `{}`, `{"name":"x"}`, `{"name":"x","for":"user"}`, `{"name":"x","for":"user","items":null}`,
		`{"name":"x","for":"user","items":{}}`, `{"name":"x","for":"all","items":[]}`, `{"for":"user","items":[]}`,
		`{"name":"x","for":"user","items":[],"version":7}`, `{"name":"x","for":"user","items":[],"id":"tpl_x"}`,
		`{"name":"x","for":"user","items":[],"versions":[]}`} {
		got := post(body)
		require.Equal(t, 400, got.status, "%s: %s", body, got.body)
		require.Equal(t, "invalid_request", got.code(t))
	}
	// One item is refused by its place and a fixed word. Nothing of it is repeated.
	for item, reason := range map[string]string{
		`{"path":"secretword.md"}`: "step", `{"path":"secretword.md","note":"x","folder":true}`: "step",
		`{"path":"secretword","folder":false}`: "step", `{"note":"secretword"}`: "empty",
		`{"path":"../secretword.md","note":"x"}`: "dot_part", `{"path":"/secretword.md","note":"x"}`: "empty",
		`{"path":".muninn/secretword.md","note":"x"}`: "reserved", `{"path":"a.vec/secretword.md","note":"x"}`: "inside_collection",
		`{"path":"secretword.db","note":"SQLite format 3"}`: "ending", `{"path":"secretword.db","table":[]}`: "no_statements",
		`{"path":"a.db","table":["ATTACH 'secretword' AS x"]}`:                                                 "not_allowed",
		`{"path":"a.db","table":["CREATE VIRTUAL TABLE secretword USING rtree(a,b,c)"]}`:                       "not_allowed",
		`{"path":"a.db","table":["CREATE TABLE t (a)","CREATE VIEW secretword AS SELECT sqlite_version() x"]}`: "not_allowed",
		`{"path":"a.db","table":["secretword"]}`:                                                               "wrong", `{"path":"secretword","collection":{"dimension":0}}`: "dimension",
	} {
		got := post(`{"name":"x","for":"user","items":[{"path":"ok","folder":true},` + item + `]}`)
		require.Equal(t, 400, got.status, "%s: %s", item, got.body)
		require.EqualValues(t, 1, got.detail(t, "step"), "%s: %s", item, got.body)
		require.Equal(t, reason, got.detail(t, "reason"), item)
		require.NotContains(t, string(got.body), "secretword")
	}
	got := post(`{"name":"x","for":"user","items":[{"path":"a","collection":{"embed":true}}]}`)
	require.Equal(t, 409, got.status)
	require.Equal(t, "embed_unavailable", got.code(t))
	many := strings.TrimSuffix(strings.Repeat(`{"path":"a","folder":true},`, domain.MaxSteps+1), ",")
	require.Equal(t, 400, post(`{"name":"x","for":"user","items":[`+many+`]}`).status)
	require.Equal(t, 400, post(`{"name":"x","for":"user","items":[{"path":"a.md","note":"`+strings.Repeat("x", maxTemplate)+`"}]}`).status)
	require.Empty(t, w.do(token, "GET", templates, nil).json(t)["templates"])
}

// Whoever lacks the right learns nothing: one that is there and one that is not are refused with the same words.
func TestAdminTemplates_WhoMay(t *testing.T) {
	w := newWorld(t)
	_, owner := w.member("owner")
	made := w.do(owner, "POST", templates, js(`{"name":"s","for":"user","items":[]}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	there, missing := templates+"/"+made.json(t)["id"].(string), templates+"/"+ids.New("tpl")
	_, developer := w.member("developer")
	_, reader := w.member("reader")
	_, boss := w.member("admin")
	elsewhere := testkit.NewIssuer(t, testkit.Cache(w.clock), w.clock)
	elsewhere.Base = w.issuer.Base
	for name, c := range map[string]struct {
		token         string
		read, changes bool
		refused       int
	}{
		"owner": {owner, true, true, 0}, "admin": {boss, true, true, 0}, "developer": {developer, true, false, 403},
		"reader": {reader, true, false, 403}, "a user": {w.token, false, false, 403},
		"an application":            {w.issuer.AppToken(t, map[string]any{"sub": w.user}, "muninn.user"), false, false, 403},
		"a user's own key":          {w.issuer.KeyWith(t, map[string]any{"user": w.user}, "muninn.user"), false, false, 403},
		"a key that manages":        {w.issuer.Key(t, "muninn.config.write"), false, true, 403},
		"a key that reads":          {w.issuer.Key(t, "muninn.spaces.read"), true, false, 403},
		"a key of the files":        {w.issuer.Key(t, "muninn.shared.read", "muninn.shared.write"), false, false, 403},
		"a key of shared spaces":    {w.issuer.Key(t, "muninn.shared.manage"), false, false, 403},
		"nobody":                    {"", false, false, 401},
		"an owner of another place": {elsewhere.Token(t, map[string]any{"sub": ids.New("usr"), "role": "owner"}), false, false, 401},
	} {
		if c.read {
			require.Equal(t, 200, w.do(c.token, "GET", templates, nil).status, name)
			require.Equal(t, 200, w.do(c.token, "GET", there, nil).status, name)
			require.Equal(t, 404, w.do(c.token, "GET", missing, nil).status, name)
		} else {
			require.Equal(t, c.refused, w.do(c.token, "GET", templates, nil).status, name)
			alike(t, name, w.do(c.token, "GET", there, nil), w.do(c.token, "GET", missing, nil), c.refused)
		}
		if c.changes {
			got := w.do(c.token, "POST", templates, js(`{"name":"by `+name+`","for":"user","items":[]}`))
			require.Equal(t, 201, got.status, "%s: %s", name, got.body)
			own := templates + "/" + got.json(t)["id"].(string)
			require.Equal(t, 200, w.do(c.token, "PATCH", own, js(`{"version":1,"is_default":false}`)).status, name)
			require.Equal(t, 204, w.do(c.token, "DELETE", own, nil).status, name)
			continue
		}
		require.Equal(t, c.refused, w.do(c.token, "POST", templates, js(`{"name":"n","for":"user","items":[]}`)).status, name)
		alike(t, name, w.do(c.token, "PATCH", there, js(`{"version":1}`)), w.do(c.token, "PATCH", missing, js(`{"version":1}`)), c.refused)
		alike(t, name, w.do(c.token, "DELETE", there, nil), w.do(c.token, "DELETE", missing, nil), c.refused)
	}
	require.Equal(t, 200, w.do(owner, "GET", there, nil).status)
}

// alike holds two refusals to the same words. Only the number of the request differs.
func alike(t *testing.T, name string, a, b answer, status int) {
	t.Helper()
	require.Equal(t, status, a.status, name)
	require.Equal(t, status, b.status, name)
	strip := func(x answer) any {
		e := x.json(t)["error"].(map[string]any)
		delete(e, "request_id")
		return e
	}
	require.Equal(t, strip(a), strip(b), name)
}

// A repeat with the same key makes one template and gives the first answer; the answer that is kept for that holds
// nothing of the template's content.
func TestAdminTemplates_Repeat(t *testing.T) {
	w := newWorld(t)
	_, token := w.member("admin")
	send := func(note string) answer {
		return w.do(token, "POST", templates, js(`{"name":"once","for":"user","is_default":true,"items":[{"path":"a.md","note":"`+note+`"}]}`), "Idempotency-Key", "k1")
	}
	first, second := send("secretword"), send("secretword")
	require.Equal(t, 201, first.status, "%s", first.body)
	require.Equal(t, 201, second.status)
	require.JSONEq(t, string(first.body), string(second.body))
	require.NotContains(t, string(first.body), "secretword")
	require.Equal(t, 409, send("another").status)
	require.Len(t, w.do(token, "GET", templates, nil).json(t)["templates"], 1)
}

// Of two that make a template of one name at the same moment one does.
func TestAdminTemplates_SameNameAtOnce(t *testing.T) {
	w := newWorld(t)
	_, token := w.member("admin")
	got := make([]answer, 4)
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() {
			got[i] = w.do(token, "POST", templates, js(fmt.Sprintf(`{"name":"one","for":"user","is_default":true,"items":[{"path":"%d","folder":true}]}`, i)))
		})
	}
	wg.Wait()
	made := 0
	for _, a := range got {
		if a.status == 201 {
			made++
			continue
		}
		require.Equal(t, 409, a.status, "%s", a.body)
		require.Equal(t, "taken", a.detail(t, "reason"))
	}
	require.Equal(t, 1, made)
}

func TestAdminShared_FromATemplate(t *testing.T) {
	w, _ := managed(t)
	_, token := w.member("admin")
	add := func(name, use string) string {
		got := w.do(token, "POST", templates, js(`{"name":"`+name+`","for":"`+use+`","items":`+items+`}`))
		require.Equal(t, 201, got.status, "%s", got.body)
		return got.json(t)["id"].(string)
	}
	team, personal := add("team", "shared"), add("personal", "user")
	made := w.do(token, "POST", admin, js(`{"name":"docs","read":"all_users","template_id":"`+team+`"}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	id := made.json(t)["id"].(string)
	require.Equal(t, team, made.json(t)["template_id"])
	require.Equal(t, team, w.do(token, "GET", admin+"/"+id, nil).json(t)["template_id"])
	require.Len(t, paths(t, w.get(root+"/"+id+"/files")), 4)
	var refusals []string
	for _, other := range []string{personal, ids.New("tpl"), "x"} {
		got := w.do(token, "POST", admin, js(`{"name":"y","read":"all_users","template_id":"`+other+`"}`))
		require.Equal(t, 400, got.status)
		e := got.json(t)["error"].(map[string]any)
		b, err := json.Marshal(e["details"])
		require.NoError(t, err)
		refusals = append(refusals, string(b))
	}
	require.Equal(t, refusals[0], refusals[1])
	require.Equal(t, refusals[0], refusals[2])
	require.Equal(t, 400, w.do(token, "PATCH", admin+"/"+id, js(`{"version":1,"template_id":"`+team+`"}`)).status)
}

// With a key the body of a template is read before the key is looked up: only so many of one caller are held at once.
func TestAdminTemplates_BodiesWithAKeyAreCounted(t *testing.T) {
	w := newWorld(t)
	_, token := w.member("admin")
	var open []*io.PipeWriter
	var done sync.WaitGroup
	defer func() {
		for _, p := range open {
			_ = p.Close()
		}
		done.Wait()
	}()
	for i := range maxTemplating {
		r, p := io.Pipe()
		open = append(open, p)
		done.Go(func() { w.do(token, "POST", templates, r, "Idempotency-Key", "held"+strconv.Itoa(i)) })
	}
	require.Eventually(t, func() bool { return w.h.templating.total() == maxTemplating }, 5*time.Second, time.Millisecond)
	got := w.do(token, "POST", templates, js(`{"name":"x","for":"user","items":[]}`), "Idempotency-Key", "one-more")
	require.Equal(t, 429, got.status, "%s", got.body)
}
