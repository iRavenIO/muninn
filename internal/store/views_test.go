package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/template"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/stretchr/testify/require"
)

const (
	views      = "/muninn/v1/views"
	adminViews = "/muninn/v1/admin/views"
	safeItems  = `[{"path":"inbox","folder":true},{"path":"notes/welcome.md","note":"Hello"},
		{"path":"data/main.db","table":["CREATE TABLE contacts (id INTEGER PRIMARY KEY, name TEXT, mail TEXT)"]}]`
	notesView  = `{"title":{"en":"Notes"},"kind":"notes","source":{"folder":"notes"}}`
	tableView  = `{"title":{"en":"People"},"kind":"table","source":{"file":"data/main.db","table":"contacts"},"config":{"columns":[{"name":"name","label":{"en":"Name"},"input":"text","in_list":true}],"sort":{"column":"name","dir":"asc"},"key":"id"}}`
	formView   = `{"title":{"en":"Me"},"kind":"form","source":{"file":"data/main.db","table":"contacts"},"config":{"columns":[{"name":"mail","label":{"en":"Mail"},"input":"email"}]}}`
	memoryView = `{"title":{"en":"About me"},"kind":"memory","source":{},"config":{"kinds":["fact"],"labels":{"fact":{"en":"Facts"}},"group_by":"month","can_add":true}}`
	filesView  = `{"title":{"en":"Inbox"},"kind":"files","source":{"folder":"inbox"},"config":{"types":["image/*"],"max_mb":25}}`
)

type sectioned struct {
	*world
	admin  string
	groups *whotest.Groups
}

// sections is a world with a default template for users and a table of sections.
func sections(t *testing.T) sectioned {
	w, groups := managed(t)
	w.gate.Views = &whotest.Views{}
	w.gate.TableSchema = w.gate.Files.(*template.Maker).Schema
	w.gate.DefaultLanguage = func(context.Context) string { return "en" }
	_, admin := w.member("admin")
	made := w.do(admin, "POST", templates, js(`{"name":"safe","for":"user","is_default":true,"items":`+safeItems+`}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	return sectioned{w, admin, groups}
}

func (s sectioned) add(body string) map[string]any {
	s.t.Helper()
	got := s.do(s.admin, "POST", adminViews, js(body))
	require.Equal(s.t, 201, got.status, "%s", got.body)
	return got.json(s.t)
}

// titles are the English titles that a caller is shown.
func (s sectioned) titles(token string) []string {
	s.t.Helper()
	got := s.do(token, "GET", views, nil)
	require.Equal(s.t, 200, got.status, "%s", got.body)
	out := []string{}
	for _, v := range got.json(s.t)["views"].([]any) {
		m := v.(map[string]any)
		require.NotContains(s.t, m, "visible_to")
		out = append(out, m["title"].(map[string]any)["en"].(string))
	}
	return out
}

func with(body, field string) string { return strings.TrimSuffix(body, "}") + "," + field + "}" }

func TestViews_UserGetsOnlyVisibleAndEnabled(t *testing.T) {
	s := sections(t)
	mine, other := ids.New("grp"), ids.New("grp")
	s.groups.Set(mine, other)
	s.add(notesView)
	s.add(with(tableView, `"visible_to":["`+mine+`"]`))
	s.add(with(formView, `"visible_to":["`+other+`"]`))
	s.add(with(memoryView, `"visible_to":[]`))
	s.add(with(filesView, `"enabled":false`))

	// The published record decides, not what the token says.
	user := ids.New("usr")
	s.issuer.User(t, user, map[string]any{"groups": []string{mine}})
	token := s.issuer.Token(t, map[string]any{"sub": user, "groups": []string{other}})
	require.Equal(t, []string{"Notes", "People"}, s.titles(token))
	// A token of before the user left the group gives nothing by it.
	left := ids.New("usr")
	s.issuer.User(t, left, map[string]any{"groups": []string{}})
	require.Equal(t, []string{"Notes"}, s.titles(s.issuer.Token(t, map[string]any{"sub": left, "groups": []string{mine}})))

	// No key and no application, of a user or of anybody.
	for name, c := range map[string]string{
		"application": s.issuer.AppToken(t, map[string]any{"sub": user}, "muninn.user"),
		"user's key":  s.issuer.KeyWith(t, map[string]any{"user": user}, "muninn.user"),
		"key":         s.issuer.KeyWith(t, nil, "muninn.spaces.read"),
	} {
		got := s.do(c, "GET", views, nil)
		require.Equal(t, 403, got.status, "%s: %s", name, got.body)
	}
	require.Equal(t, 401, s.do("", "GET", views, nil).status)
	gone := s.issuer.Token(t, map[string]any{"sub": ids.New("usr")})
	require.Equal(t, 403, s.do(gone, "GET", views, nil).status, "no published record")
}

func TestViews_AdminRoutes_WhoMay(t *testing.T) {
	s := sections(t)
	id := s.add(notesView)["id"].(string)
	writes := [][3]string{{"POST", adminViews, notesView}, {"PATCH", adminViews + "/" + id, `{"version":1,"enabled":false}`},
		{"DELETE", adminViews + "/" + id, ""}, {"POST", adminViews + "/order", `{"ids":["` + id + `"]}`}}
	reads := [][3]string{{"GET", adminViews, ""}, {"GET", adminViews + "/" + id, ""}}
	app := s.issuer.AppToken(t, map[string]any{"sub": ids.New("usr"), "role": "owner"}, "muninn.user")
	key := s.issuer.KeyWith(t, nil, "muninn.spaces.read", "muninn.config.write")
	nobody := s.issuer.Token(t, map[string]any{"sub": ids.New("usr")})
	_, reader := s.member("reader")

	before := s.do(s.admin, "GET", adminViews, nil)
	for _, c := range append(writes, reads...) {
		for name, token := range map[string]string{"application": app, "key": key, "no role": nobody} {
			got := s.do(token, c[0], c[1], js(c[2]))
			require.Equal(t, 403, got.status, "%s %s by %s: %s", c[0], c[1], name, got.body)
		}
	}
	for _, c := range writes {
		require.Equal(t, 403, s.do(reader, c[0], c[1], js(c[2])).status, "%s %s by a reader", c[0], c[1])
	}
	require.Equal(t, before.body, s.do(s.admin, "GET", adminViews, nil).body, "nothing changed")
	for _, c := range reads {
		require.Equal(t, 200, s.do(reader, c[0], c[1], nil).status)
	}
}

func (s sectioned) refused(body, field, reason string) {
	s.t.Helper()
	got := s.do(s.admin, "POST", adminViews, js(body))
	require.Equal(s.t, 400, got.status, "%s: %s", body, got.body)
	require.Equal(s.t, field, got.detail(s.t, "field"), "%s: %s", body, got.body)
	require.Equal(s.t, reason, got.detail(s.t, "reason"), "%s: %s", body, got.body)
}

func replaced(body, old, new string) string { return strings.Replace(body, old, new, 1) }

func TestViews_Validate_AllKinds(t *testing.T) {
	s := sections(t)
	for _, body := range []string{notesView, tableView, formView, memoryView, filesView} {
		s.add(body)
	}
	require.Equal(t, map[string]any{"file": "data/main.db", "table": "contacts", "row": "first"},
		s.do(s.token, "GET", views, nil).json(t)["views"].([]any)[2].(map[string]any)["source"])

	s.refused(replaced(notesView, `{"en":"Notes"}`, `{"de":"Notizen"}`), "title.en", "missing")
	s.refused(replaced(notesView, `"notes","source"`, `"pictures","source"`), "kind", "unknown_kind")
	s.refused(replaced(notesView, `"folder":"notes"`, `"folder":"nowhere"`), "source.folder", "unknown_folder")
	s.refused(replaced(notesView, `"folder":"notes"`, `"folder":".muninn"`), "source.folder", "not_a_folder")
	s.refused(replaced(notesView, `"folder":"notes"`, `"folder":"notes","file":"x"`), "source.file", "not_of_this_kind")
	s.refused(replaced(notesView, `"folder":"notes"`, `"folder":"notes","path":"x"`), "source", "not_in_the_form")
	s.refused(with(notesView, `"config":{"max_mb":1}`), "config.max_mb", "not_of_this_kind")
	s.refused(with(notesView, `"visible_to":["grp"]`), "visible_to", "not_a_group")
	s.refused(with(notesView, `"visible_to":["`+ids.New("grp")+`"]`), "visible_to", "unknown_group")
	s.refused(replaced(filesView, `image/*`, `pictures`), "config.types", "not_a_type")
	s.refused(replaced(tableView, `"input":"text"`, `"input":"choice"`), "config.columns.0.choices", "not_the_choices")
	s.refused(replaced(tableView, `"input":"text"`, `"input":"colour"`), "config.columns.0.input", "unknown_input")
	s.refused(replaced(memoryView, `"month"`, `"day"`), "config.group_by", "not_a_grouping")
}

func TestViews_UnknownColumnRefused(t *testing.T) {
	s := sections(t)
	s.refused(replaced(tableView, `"name":"name"`, `"name":"phone"`), "config.columns.0.name", "unknown_column")
	s.refused(replaced(tableView, `"column":"name"`, `"column":"phone"`), "config.sort.column", "unknown_column")
	s.refused(replaced(tableView, `"key":"id"`, `"key":"nr"`), "config.key", "unknown_column")
	s.refused(replaced(formView, `"name":"mail"`, `"name":"Mail"`), "config.columns.0.name", "unknown_column")
	s.refused(replaced(tableView, `"table":"contacts"`, `"table":"people"`), "source.table", "unknown_table")
	s.refused(replaced(formView, `data/main.db`, `data/other.db`), "source.file", "unknown_file")
	// A change is checked as a new section is.
	id := s.add(tableView)["id"].(string)
	got := s.do(s.admin, "PATCH", adminViews+"/"+id, js(`{"version":1,"source":{"file":"data/main.db","table":"people"}}`))
	require.Equal(t, "source.table", got.detail(t, "field"), "%s", got.body)
	require.EqualValues(t, 1, s.do(s.admin, "GET", adminViews+"/"+id, nil).json(t)["version"])
}

// A section of a shared space is checked against what that space holds, for a member who may read it.
func TestViews_SharedSource(t *testing.T) {
	s := sections(t)
	made := s.do(s.admin, "POST", templates, js(`{"name":"ref","for":"shared","items":`+safeItems+`}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	space := s.do(s.admin, "POST", admin, js(`{"name":"ref","read":"all_users","template_id":"`+made.json(t)["id"].(string)+`"}`))
	require.Equal(t, 201, space.status, "%s", space.body)
	shared := space.json(t)["id"].(string)
	of := func(body, space string) string { return replaced(body, `"source":{`, `"source":{"space":"`+space+`",`) }

	s.add(of(notesView, shared))
	s.add(of(tableView, shared))
	s.refused(of(replaced(notesView, `"folder":"notes"`, `"folder":"nowhere"`), shared), "source.folder", "unknown_folder")
	s.refused(of(replaced(tableView, `"name":"name"`, `"name":"phone"`), shared), "config.columns.0.name", "unknown_column")
	s.refused(of(replaced(tableView, `data/main.db`, `data/other.db`), shared), "source.file", "unknown_file")
	// One that is not there is told as one that may not be read.
	s.refused(of(notesView, ids.New("spc")), "source.space", "not_readable")
}

func TestViews_Limit30(t *testing.T) {
	s := sections(t)
	for range 30 {
		s.add(memoryView)
	}
	s.refused(memoryView, "views", "too_many")
}

func TestViews_OrderChangeRemove(t *testing.T) {
	s := sections(t)
	a, b := s.add(notesView)["id"].(string), s.add(memoryView)["id"].(string)
	for _, bad := range []string{`["` + a + `"]`, `["` + a + `","` + a + `"]`, `["` + a + `","` + b + `","x"]`} {
		got := s.do(s.admin, "POST", adminViews+"/order", js(`{"ids":`+bad+`}`))
		require.Equal(t, "ids", got.detail(t, "field"), "%s: %s", bad, got.body)
	}
	got := s.do(s.admin, "POST", adminViews+"/order", js(`{"ids":["`+b+`","`+a+`"]}`))
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, []string{"About me", "Notes"}, s.titles(s.token))

	got = s.do(s.admin, "PATCH", adminViews+"/"+a, js(`{"version":1,"title":{"en":"Papers"},"can_edit":false}`))
	require.Equal(t, 200, got.status, "%s", got.body)
	require.EqualValues(t, 2, got.json(t)["version"])
	got = s.do(s.admin, "PATCH", adminViews+"/"+a, js(`{"version":1,"enabled":false}`))
	require.Equal(t, 409, got.status)
	require.EqualValues(t, 2, got.detail(t, "version"))
	require.Equal(t, 204, s.do(s.admin, "DELETE", adminViews+"/"+b, nil).status)
	require.Equal(t, 404, s.do(s.admin, "DELETE", adminViews+"/"+b, nil).status)
	require.Equal(t, []string{"Papers"}, s.titles(s.token))
}

func TestViews_GroupDeleted_LeavesVisibleTo(t *testing.T) {
	s := sections(t)
	group := ids.New("grp")
	s.groups.Set(group)
	id := s.add(with(notesView, `"visible_to":["`+group+`"]`))["id"].(string)
	data, err := json.Marshal(map[string]string{"group": group})
	require.NoError(t, err)
	require.NoError(t, s.gate.GroupDeleted(t.Context(), queue.Message{Data: data}))
	require.NoError(t, s.gate.GroupDeleted(t.Context(), queue.Message{Data: data}), "a repeat is no fault")
	got := s.do(s.admin, "GET", adminViews+"/"+id, nil).json(t)
	require.Equal(t, []any{}, got["visible_to"], "nobody, not everybody")
	require.Empty(t, s.titles(s.token))
}

// A section whose table is gone from the default template can still be switched off, renamed and given to others; it
// is looked at again when it is switched on or when what it shows is said.
func TestViews_NoLongerFits_StillChanged(t *testing.T) {
	s := sections(t)
	id := s.add(tableView)["id"].(string)
	made := s.do(s.admin, "POST", templates, js(`{"name":"other","for":"user","items":[{"path":"inbox","folder":true}]}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	for _, row := range s.do(s.admin, "GET", templates, nil).json(t)["templates"].([]any) {
		m := row.(map[string]any)
		if m["name"] == "other" {
			got := s.do(s.admin, "PATCH", templates+"/"+m["id"].(string), js(`{"version":1,"is_default":true}`))
			require.Equal(t, 200, got.status, "%s", got.body)
		}
	}
	at := adminViews + "/" + id
	got := s.do(s.admin, "PATCH", at, js(`{"version":1,"enabled":false,"title":{"en":"Gone"},"visible_to":[]}`))
	require.Equal(t, 200, got.status, "%s", got.body)
	for _, body := range []string{`{"version":2,"enabled":true}`,
		`{"version":2,"source":{"file":"data/main.db","table":"contacts"}}`, `{"version":2,"min_template_version":2}`} {
		got = s.do(s.admin, "PATCH", at, js(body))
		require.Equal(t, "source.file", got.detail(t, "field"), "%s: %s", body, got.body)
	}
}

func TestViews_WithoutRowid_NeedsKey(t *testing.T) {
	s := sections(t)
	made := s.do(s.admin, "POST", templates, js(`{"name":"bare","for":"user","items":[{"path":"data/main.db",
		"table":["CREATE TABLE contacts (id TEXT PRIMARY KEY, name TEXT, mail TEXT) WITHOUT ROWID"]}]}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	got := s.do(s.admin, "PATCH", templates+"/"+made.json(t)["id"].(string), js(`{"version":1,"is_default":true}`))
	require.Equal(t, 200, got.status, "%s", got.body)
	s.refused(replaced(tableView, `,"key":"id"`, ``), "config.key", "key_needed")
	s.refused(replaced(tableView, `"key":"id"`, `"key":"rowid"`), "config.key", "unknown_column")
	s.add(tableView)
}
