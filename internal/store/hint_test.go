package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// hint is what the header of a user's space says about its template.
func (s sectioned) hint(user string) (h space.Header) {
	s.t.Helper()
	require.NoError(s.t, json.Unmarshal(s.mem.objects["u/"+user+"/space"], &h))
	return h
}

// patch writes another hint into the header, as an older copy or a lost write left it.
func (s sectioned) patch(user string, to *space.Template) {
	s.t.Helper()
	h := s.hint(user)
	h.Template = to
	b, err := json.Marshal(h)
	require.NoError(s.t, err)
	s.mem.objects["u/"+user+"/space"] = b
}

// newUser is a user who has no space yet, with their sign-in.
func (s sectioned) newUser() (string, string) {
	s.t.Helper()
	user := ids.New("usr")
	s.issuer.User(s.t, user, nil)
	return user, s.issuer.Token(s.t, map[string]any{"sub": user})
}

// A new space of a template with two versions, with each write in turn failing: the hint is never ahead of the
// commits, and the next look brings the space up.
func TestNewSpace_SecondVersionFailsAtEachWrite(t *testing.T) {
	for at := 1; ; at++ {
		s, id := versionedWorld(t)
		require.Equal(t, "active", s.draft(id, addPhone, 0))
		user, token := s.newUser()
		writes := 0
		s.mem.onPut = func(_ string, r io.Reader) io.Reader {
			if writes++; writes == at {
				return iotest.ErrReader(errors.New("away"))
			}
			return r
		}
		s.do(token, "GET", "/muninn/v1/spaces/me", nil)
		s.mem.onPut = nil
		if h, there := s.mem.objects["u/"+user+"/space"]; there && len(s.mem.under("/"+user+"/log/")) < 2 {
			require.NotContains(t, string(h), `"version":2}`, "write %d: the hint ran ahead", at)
		}
		s.clock.Add(11 * time.Minute)
		token = s.issuer.Token(t, map[string]any{"sub": user})
		v, columns := s.version(token, user)
		require.Equal(t, 2, v, "write %d", at)
		require.Equal(t, "id,name,mail,phone", columns, "write %d", at)
		require.Equal(t, 2, s.hint(user).Template.Version, "write %d", at)
		if writes < at {
			require.Greater(t, at, 4)
			return
		}
	}
}

// A hint that is higher than the commits, or names another template, is mended when the space is opened.
func TestOpen_WrongHintMended(t *testing.T) {
	for name, wrong := range map[string]func(id string) *space.Template{
		"ahead":            func(id string) *space.Template { return &space.Template{ID: id, Version: 9} },
		"another template": func(string) *space.Template { return &space.Template{ID: ids.New("tpl"), Version: 1} },
	} {
		t.Run(name, func(t *testing.T) {
			s, id, user, token := behind(t)
			require.Equal(t, "active", s.draft(id, addPhone, 0))
			s.patch(user, wrong(id))
			v, columns := s.version(token, user)
			require.Equal(t, 2, v)
			require.Equal(t, "id,name,mail,phone", columns)
			require.Equal(t, &space.Template{ID: id, Version: 2}, s.hint(user).Template)
		})
	}
}

// A header that names a template which the commits do not, holds a waiting version of that template for ever unless the
// catch-up mends it.
func TestCatchUp_HeaderNamesAnotherTemplate(t *testing.T) {
	s, id, users := waitingBehind(t, 2)
	made := s.do(s.admin, "POST", templates, js(`{"name":"b","for":"user","items":[{"path":"b","folder":true}]}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	other := made.json(t)["id"].(string)
	require.Equal(t, 200, s.do(s.admin, "PATCH", templates+"/"+other, js(`{"version":1,"is_default":true}`)).status)
	stray, token := s.newUser()
	require.Equal(t, 200, s.do(token, "GET", "/muninn/v1/spaces/me", nil).status)
	s.patch(stray, &space.Template{ID: id, Version: 1})
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.Equal(t, []string{"past", "past", "active"}, s.states(id))
	require.Equal(t, &space.Template{ID: other, Version: 1}, s.hint(stray).Template)
	require.Equal(t, "id,name,mail,phone,city", s.table(users[0]))
}

// One space that cannot be read, between two good ones, is listed as failed and holds back nobody.
func TestCatchUp_UnreadableSpaceHoldsBackNobody(t *testing.T) {
	for name, damage := range map[string]func(s sectioned, user string){
		"header": func(s sectioned, user string) { s.mem.objects["u/"+user+"/space"] = []byte("no header") },
		"key": func(s sectioned, user string) {
			h := s.hint(user)
			h.KeySealed = "no key"
			b, err := json.Marshal(h)
			require.NoError(s.t, err)
			s.mem.objects["u/"+user+"/space"] = b
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, id := versionedWorld(t)
			var users []string
			for range 3 {
				user, token := s.newUser()
				require.Equal(t, 200, s.do(token, "GET", "/muninn/v1/spaces/me", nil).status)
				users = append(users, user)
			}
			damage(s, users[1])
			require.Equal(t, "active", s.draft(id, addPhone, 0), "nobody who reads is behind version 1")
			require.Equal(t, "waiting", s.draft(id, addCity, 0))
			require.NoError(t, s.gate.CatchUp(t.Context()))
			require.Equal(t, []string{"past", "past", "active"}, s.states(id))
			for _, user := range []string{users[0], users[2]} {
				require.Equal(t, "id,name,mail,phone,city", s.table(user))
			}
			got := s.do(s.admin, "GET", templates+"/"+id+"/versions/2/failed", nil)
			require.Equal(t, 200, got.status, "%s", got.body)
			require.Equal(t, []any{map[string]any{"user": users[1], "reason": "unreadable"}}, got.json(t)["failed"])
			row := s.do(s.admin, "GET", templates+"/"+id+"/versions", nil).json(t)["versions"].([]any)[1].(map[string]any)
			require.EqualValues(t, 2, row["spaces_done"])
			require.EqualValues(t, 1, row["spaces_failed"])
		})
	}
}

// A chain of two corrections whose last one needs what the first made: every new space would pass both over.
func TestCorrects_ChainCheckedFromItsStart(t *testing.T) {
	s, id := versionedWorld(t)
	at := templates + "/" + id + "/versions"
	phones := `{"step":"table","path":"phones.db","statements":["CREATE TABLE phones (a)"]}`
	require.Equal(t, "active", s.draft(id, `{"steps":[`+phones+`]}`, 0))
	require.Equal(t, "active", s.draft(id, `{"steps":[`+phones+`]}`, 2))
	needs := `{"steps":[{"step":"sql","path":"phones.db","statements":["ALTER TABLE phones ADD COLUMN b"],
		"unless":"SELECT 1 FROM pragma_table_info('phones') WHERE name = 'b'"}],"corrects":3}`
	got := s.do(s.admin, "POST", at, js(needs))
	require.Equal(t, "no_table_file", got.detail(t, "reason"), "%s", got.body)
}

// An unless that is true before the step has run would leave its statements unrun in every space.
func TestCheck_UnlessTrueBeforeTheStep_Refused(t *testing.T) {
	s, id := versionedWorld(t)
	got := s.do(s.admin, "POST", templates+"/"+id+"/versions", js(`{"steps":[{"step":"sql","path":"data/main.db",
		"statements":["UPDATE nothing SET a = 1"],"unless":"SELECT 1"}]}`))
	require.Equal(t, "unless_already_true", got.detail(t, "reason"), "%s", got.body)
}

// While a copy of the release before may run, nothing that it cannot read is published.
func TestPublish_WhileUpgrading_Refused(t *testing.T) {
	s, id := versionedWorld(t)
	old := true
	s.gate.WriteOld = func(context.Context) bool { return old }
	at := templates + "/" + id + "/versions"
	require.Equal(t, 201, s.do(s.admin, "POST", at, js(addPhone)).status)
	got := s.do(s.admin, "POST", at+"/2/publish", nil)
	require.Equal(t, 409, got.status, "%s", got.body)
	require.Equal(t, "upgrade_running", got.code(t))
	require.Equal(t, []string{"active", "draft"}, s.states(id))
	// What the release before reads too is published as ever.
	require.Equal(t, 200, s.do(s.admin, "PATCH", at+"/2", js(`{"steps":[{"step":"folder","path":"new"}]}`)).status)
	require.Equal(t, 200, s.do(s.admin, "POST", at+"/2/publish", nil).status)
	old = false
	require.Equal(t, "active", s.draft(id, addPhone, 0))
}

// A moved folder of 150 files, more than a caller's commit holds, goes in one commit.
func TestMove_FolderOf150Files_OneCommit(t *testing.T) {
	s, id := versionedWorld(t)
	user, token := s.newUser()
	require.Equal(t, 200, s.do(token, "GET", "/muninn/v1/spaces/me", nil).status)
	for i := range 150 {
		require.Equal(t, 201, s.do(token, "PUT", root+"/me/files/path:bulk%2F"+strconv.Itoa(i)+".md", strings.NewReader("x"), "odin-base", "0").status)
	}
	require.Equal(t, "active", s.draft(id, `{"steps":[{"step":"move","from":"bulk","to":"archive"}]}`, 0))
	logs := len(s.mem.under("/log/"))
	require.Equal(t, 2, s.open(user))
	require.Len(t, s.mem.under("/log/"), logs+1, "one commit")
	got := s.do(token, "GET", root+"/me/files?prefix=archive/&limit=200", nil)
	require.Len(t, got.json(t)["files"], 150, "%s", got.body)
	require.Empty(t, s.do(token, "GET", root+"/me/files?prefix=bulk/", nil).json(t)["files"])
	// A copy that starts anew reads the long commit from the store.
	s.gate.Spaces = s.freshSpaces()
	require.Len(t, s.do(token, "GET", root+"/me/files?prefix=archive/&limit=200", nil).json(t)["files"], 150)
}

// freshSpaces holds nothing of any space, as a copy that was just started.
func (s sectioned) freshSpaces() *space.Spaces {
	o := s.gate.Spaces
	return &space.Spaces{Objects: o.Objects, Cache: o.Cache, Queue: o.Queue, Keys: o.Keys, Clock: o.Clock,
		Conditional: o.Conditional, Limits: o.Limits, CacheBytes: o.CacheBytes, Hold: o.Hold, Lock: o.Lock}
}
