package store

import (
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/credential"

	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

const addPhone = `{"steps":[{"step":"sql","path":"data/main.db","statements":["ALTER TABLE contacts ADD COLUMN phone TEXT"],
	"unless":"SELECT 1 FROM pragma_table_info('contacts') WHERE name = 'phone'"}]}`

// versionedWorld has the default template of the sections' tests and gives its id.
func versionedWorld(t *testing.T) (sectioned, string) {
	s := sections(t)
	list := s.do(s.admin, "GET", templates, nil).json(t)["templates"].([]any)
	return s, list[0].(map[string]any)["id"].(string)
}

func (s sectioned) states(id string) []string {
	out := []string{}
	for _, v := range s.do(s.admin, "GET", templates+"/"+id+"/versions", nil).json(s.t)["versions"].([]any) {
		out = append(out, v.(map[string]any)["state"].(string))
	}
	return out
}

func TestStates_OneWaitingOneActive(t *testing.T) {
	s, id := versionedWorld(t)
	at := templates + "/" + id + "/versions"
	got := s.do(s.admin, "POST", at, js(addPhone))
	require.Equal(t, 201, got.status, "%s", got.body)
	require.Equal(t, "draft", got.json(t)["state"])
	got = s.do(s.admin, "POST", at, js(addPhone))
	require.Equal(t, "draft_there", got.detail(t, "reason"), "%s", got.body)
	require.Equal(t, []string{"active", "draft"}, s.states(id))
	require.Equal(t, 200, s.do(s.admin, "PATCH", at+"/2", js(addPhone)).status)
	require.Equal(t, "not_a_draft", s.do(s.admin, "PATCH", at+"/1", js(addPhone)).detail(t, "reason"))
	require.Equal(t, "no_table_file", s.do(s.admin, "PATCH", at+"/2",
		js(`{"steps":[{"step":"sql","path":"x.db","statements":["UPDATE c SET a = 1"],"unless":"SELECT 1"}]}`)).detail(t, "reason"))
	// The space that was made above has version 1, so nothing is behind it: the next is active at once.
	got = s.do(s.admin, "POST", at+"/2/publish", nil)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, []string{"past", "active"}, s.states(id))
	require.Equal(t, 200, s.do(s.admin, "POST", at+"/2/publish", nil).status, "a repeat does no harm")
	require.Equal(t, "not_a_draft", s.do(s.admin, "POST", at+"/1/publish", nil).detail(t, "reason"))
	require.Equal(t, 404, s.do(s.admin, "POST", at+"/9/publish", nil).status)
	require.Equal(t, 404, s.do(s.admin, "POST", templates+"/"+ids.New("tpl")+"/versions", js(addPhone)).status)
	_, reader := s.member("reader")
	require.Equal(t, 403, s.do(reader, "POST", at, js(addPhone)).status)
	require.Equal(t, 200, s.do(reader, "GET", at, nil).status)
}

func TestTry_CommitsNothing(t *testing.T) {
	s, id := versionedWorld(t)
	at := templates + "/" + id + "/versions"
	user := ids.New("usr")
	s.issuer.User(t, user, nil)
	require.Equal(t, 200, s.do(s.issuer.Token(t, map[string]any{"sub": user}), "GET", "/muninn/v1/spaces/me", nil).status)
	require.Equal(t, 201, s.do(s.admin, "POST", at, js(addPhone)).status)
	before := append(s.mem.under("/log/"), s.mem.under("/v/")...)
	_, owner := s.member("owner")
	got := s.do(owner, "POST", at+"/2/try", js(`{"space":"`+user+`"}`))
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, []any{map[string]any{"op": "put", "path": "data/main.db"}}, got.json(t)["changes"])
	require.Equal(t, before, append(s.mem.under("/log/"), s.mem.under("/v/")...), "nothing is written")
	_, reader := s.member("reader")
	require.Equal(t, 403, s.do(reader, "POST", at+"/2/try", js(`{"space":"`+user+`"}`)).status)
}

// behind is a world with a user whose space has version 1, and version 2 published.
func behind(t *testing.T) (s sectioned, id, user, token string) {
	s, id = versionedWorld(t)
	user = ids.New("usr")
	s.issuer.User(t, user, nil)
	token = s.issuer.Token(t, map[string]any{"sub": user})
	require.Equal(t, 200, s.do(token, "GET", "/muninn/v1/spaces/me", nil).status)
	return s, id, user, token
}

func (s sectioned) publish(id string, steps ...string) {
	s.t.Helper()
	at := templates + "/" + id + "/versions"
	for _, body := range steps {
		got := s.do(s.admin, "POST", at, js(body))
		require.Equal(s.t, 201, got.status, "%s", got.body)
		n := strconv.Itoa(int(got.json(s.t)["version"].(float64)))
		got = s.do(s.admin, "POST", at+"/"+n+"/publish", nil)
		require.Equal(s.t, 200, got.status, "%s", got.body)
		// The space is behind from here on, so a further version would wait; it is made active as it would be.
		if got.json(s.t)["state"] == "waiting" {
			done, err := s.gate.Templates.Move(s.t.Context(), domain.TemplateRef{ID: id, Version: int(got.json(s.t)["version"].(float64))},
				"waiting", "active", s.clock.Now(), "")
			require.NoError(s.t, err)
			require.True(s.t, done)
		}
	}
}

// version is the template version that the user's space says it has, and the columns of its table.
func (s sectioned) version(token, user string) (int, string) {
	s.t.Helper()
	got := s.do(token, "GET", "/muninn/v1/spaces/me", nil)
	require.Equal(s.t, 200, got.status, "%s", got.body)
	return int(got.json(s.t)["template"].(map[string]any)["version"].(float64)), s.table(user)
}

// table is the columns of the table of a user's space, as the space has it now.
func (s sectioned) table(user string) string {
	s.t.Helper()
	ctx := s.t.Context()
	a, err := s.gate.Resolve(ctx, credential.Caller{Kind: credential.User, User: user}, "me", true)
	require.NoError(s.t, err)
	rd, err := a.Read(ctx, who.Opening{})
	require.NoError(s.t, err)
	st, err := rd.State(ctx)
	require.NoError(s.t, err)
	f := st.At("data/main.db")
	body, v, err := rd.Open(ctx, f.ID, f.Newest())
	require.NoError(s.t, err)
	defer func() { _ = body.Close() }()
	file, err := sqlbox.Load(body, v.Size)
	require.NoError(s.t, err)
	defer file.Close()
	d, err := sqlbox.OpenRead(ctx, file)
	require.NoError(s.t, err)
	defer d.Close()
	schema, err := d.Schema(ctx)
	require.NoError(s.t, err)
	var names []string
	for _, c := range schema.Tables[0].Columns {
		names = append(names, c.Name)
	}
	return strings.Join(names, ",")
}

const addCity = `{"steps":[{"step":"sql","path":"data/main.db","statements":["ALTER TABLE contacts ADD COLUMN city TEXT"],
	"unless":"SELECT 1 FROM pragma_table_info('contacts') WHERE name = 'city'"},{"step":"note","path":"notes/new.md","text":"new"}]}`

func TestOpen_BehindSpace_MigratedThenServed(t *testing.T) {
	s, id, user, token := behind(t)
	s.publish(id, addPhone)
	v, schema := s.version(token, user)
	require.Equal(t, 2, v)
	require.Equal(t, "id,name,mail,phone", schema)
	commits := len(s.mem.under("/log/"))
	s.version(token, user)
	require.Len(t, s.mem.under("/log/"), commits, "once")
}

func TestOpen_TwoVersionsBehind_InOrder(t *testing.T) {
	s, id, user, token := behind(t)
	commits := len(s.mem.under("/log/"))
	s.publish(id, addPhone, addCity)
	v, schema := s.version(token, user)
	require.Equal(t, 3, v)
	require.Equal(t, "id,name,mail,phone,city", schema, "in order")
	require.Len(t, s.mem.under("/log/"), commits+2, "one commit for each version")
}

// Every write of the object store fails in turn while a space is brought up: the request is answered, the space keeps
// what it had, and a later opening finishes it.
func TestOpen_FailureAtEachWrite(t *testing.T) {
	for at := 1; ; at++ {
		s, id, user, token := behind(t)
		s.publish(id, addCity)
		writes := 0
		s.mem.onPut = func(_ string, r io.Reader) io.Reader {
			if writes++; writes == at {
				return iotest.ErrReader(errors.New("away"))
			}
			return r
		}
		got := s.do(token, "GET", "/muninn/v1/spaces/me", nil)
		s.mem.onPut = nil
		require.Equal(t, 200, got.status, "write %d: %s", at, got.body)
		s.clock.Add(11 * time.Minute)
		token = s.issuer.Token(t, map[string]any{"sub": user})
		v, schema := s.version(token, user)
		require.Equal(t, 2, v, "write %d", at)
		require.Equal(t, "id,name,mail,city", schema, "write %d", at)
		if writes < at {
			return
		}
	}
}

// A version that a space cannot take, here because it has no room for it.
const addBig = `{"steps":[{"step":"note","path":"notes/big.md","text":"0123456789012345678901234567890123456789"}]}`

func (s sectioned) header(user string) string {
	s.t.Helper()
	return string(s.mem.objects["u/"+user+"/space"])
}

func full(s sectioned) func() {
	was := s.limits
	s.world.limits.SpaceBytes = 1
	return func() { s.world.limits = was }
}

func TestFailingStep_SpaceUnchangedAndReadable(t *testing.T) {
	s, id, user, token := behind(t)
	s.publish(id, addBig)
	logs, objects := s.mem.under("/log/"), s.mem.under("/v/")
	free := full(s)
	got := s.do(token, "GET", "/muninn/v1/spaces/me", nil)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, logs, s.mem.under("/log/"), "no commit")
	require.Subset(t, s.mem.under("/v/"), objects)
	require.Equal(t, "id,name,mail", s.table(user))
	require.Contains(t, s.header(user), `"migration_failed":{"version":2,"reason":"too_large"}`)
	require.NotContains(t, s.header(user), "big", "no name and no text of the space")
	free()
	// Left alone for ten minutes, then tried again, and the mark goes.
	v, _ := s.version(token, user)
	require.Equal(t, 1, v)
	s.clock.Add(11 * time.Minute)
	v, _ = s.version(s.issuer.Token(t, map[string]any{"sub": user}), user)
	require.Equal(t, 2, v)
	require.Contains(t, s.header(user), `"migration_failed":null`)
}

// The space that failed is two behind when the next version is there: it is tried at once, through each in order.
func TestCorrectedVersion_BringsUpThroughEachMissing(t *testing.T) {
	s, id, user, token := behind(t)
	s.publish(id, addBig)
	free := full(s)
	require.Equal(t, 200, s.do(token, "GET", "/muninn/v1/spaces/me", nil).status)
	free()
	commits := len(s.mem.under("/log/"))
	s.publish(id, addCity)
	v, schema := s.version(token, user)
	require.Equal(t, 3, v)
	require.Equal(t, "id,name,mail,city", schema)
	require.Len(t, s.mem.under("/log/"), commits+2)
}

// waitingBehind has spaces of several users at version 1, version 2 active and not yet in them, and version 3 waiting.
func waitingBehind(t *testing.T, users int) (s sectioned, id string, list []string) {
	s, id = versionedWorld(t)
	for range users {
		user := ids.New("usr")
		s.issuer.User(t, user, nil)
		require.Equal(t, 200, s.do(s.issuer.Token(t, map[string]any{"sub": user}), "GET", "/muninn/v1/spaces/me", nil).status)
		list = append(list, user)
	}
	at := templates + "/" + id + "/versions"
	for n, body := range []string{addPhone, addCity} {
		require.Equal(t, 201, s.do(s.admin, "POST", at, js(body)).status)
		got := s.do(s.admin, "POST", at+"/"+strconv.Itoa(n+2)+"/publish", nil)
		require.Equal(t, 200, got.status, "%s", got.body)
	}
	require.Equal(t, []string{"past", "active", "waiting"}, s.states(id))
	return s, id, list
}

func TestCatchUp_ActiveOnlyWhenAllReachedOrFailed(t *testing.T) {
	s, id, users := waitingBehind(t, 3)
	// The store refuses one space: that says nothing about it, so the version keeps waiting.
	s.mem.onPut = func(key string, r io.Reader) io.Reader {
		if strings.Contains(key, users[1]) {
			return iotest.ErrReader(errors.New("away"))
		}
		return r
	}
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.Equal(t, []string{"past", "active", "waiting"}, s.states(id))
	require.Equal(t, "id,name,mail", s.table(users[1]))
	require.Equal(t, "id,name,mail,phone", s.table(users[0]), "one that fails holds back no other")
	s.mem.onPut = nil
	s.clock.Add(11 * time.Minute)
	_, s.admin = s.member("admin") // the token of before has ended
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.Equal(t, []string{"past", "past", "active"}, s.states(id))
	require.Equal(t, "id,name,mail,phone,city", s.table(users[1]), "it reached 2 in the pass; an opening then brings it to 3")
	// The new one is reached on opening, or by the button.
	require.Equal(t, 204, s.do(s.admin, "POST", templates+"/"+id+"/catch-up", nil).status)
	require.NoError(t, s.gate.CatchUp(t.Context()))
	for _, user := range users {
		require.Equal(t, "id,name,mail,phone,city", s.table(user))
	}
}

func TestFailed_DoesNotHoldBackNextVersion(t *testing.T) {
	s, id, users := waitingBehind(t, 2)
	free := full(s)
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.Equal(t, []string{"past", "past", "active"}, s.states(id), "a note or a column that has no room marks, and waits for no one")
	got := s.do(s.admin, "GET", templates+"/"+id+"/versions/2/failed", nil)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Len(t, got.json(t)["failed"], 2)
	require.Equal(t, "too_large", got.json(t)["failed"].([]any)[0].(map[string]any)["reason"])
	free()
	require.Equal(t, 204, s.do(s.admin, "POST", templates+"/"+id+"/versions/2/retry", nil).status)
	require.NoError(t, s.gate.CatchUp(t.Context()))
	for _, user := range users {
		require.Equal(t, "id,name,mail,phone,city", s.table(user))
	}
}

func TestCatchUp_RateHeld(t *testing.T) {
	s, _, _ := waitingBehind(t, 3)
	s.gate.CatchUpRate = func() int64 { return 10 }
	began := time.Now()
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.GreaterOrEqual(t, time.Since(began), 300*time.Millisecond)
}

// draft makes a version and publishes it, and gives the answer's state.
func (s sectioned) draft(id, body string, corrects int) string {
	s.t.Helper()
	if corrects != 0 {
		body = with(body, `"corrects":`+strconv.Itoa(corrects))
	}
	at := templates + "/" + id + "/versions"
	got := s.do(s.admin, "POST", at, js(body))
	require.Equal(s.t, 201, got.status, "%s", got.body)
	got = s.do(s.admin, "POST", at+"/"+strconv.Itoa(int(got.json(s.t)["version"].(float64)))+"/publish", nil)
	require.Equal(s.t, 200, got.status, "%s", got.body)
	return got.json(s.t)["state"].(string)
}

// open opens the space of a user and gives the version it says.
func (s sectioned) open(user string) int {
	s.t.Helper()
	v, _ := s.version(s.issuer.Token(s.t, map[string]any{"sub": user}), user)
	return v
}

func TestCorrects_FailedSpaceSkipsAndOneThatHadItKeepsItsOwn(t *testing.T) {
	s, id, failed, _ := behind(t)
	had := ids.New("usr")
	s.issuer.User(t, had, nil)
	require.Equal(t, 1, s.open(had))
	require.Equal(t, "active", s.draft(id, addPhone, 0)+"", "nothing is behind version 1")
	require.Equal(t, 2, s.open(had))
	free := full(s)
	require.Equal(t, 1, s.open(failed))
	require.Contains(t, s.header(failed), `"version":2`)
	free()
	commits, mine := len(s.mem.under("/log/")), len(s.mem.under("/v/"))
	require.Equal(t, "active", s.draft(id, addCity, 2), "only failed spaces are behind")
	require.Equal(t, 3, s.open(failed))
	require.Equal(t, "id,name,mail,city", s.table(failed), "version 2 is passed over")
	require.Len(t, s.mem.under("/log/"), commits+1, "one commit")
	require.Equal(t, 3, s.open(had))
	require.Equal(t, "id,name,mail,phone,city", s.table(had), "what it had stays")
	require.Greater(t, len(s.mem.under("/v/")), mine)
}

func TestCorrects_Chain_AndTheWaitingOne(t *testing.T) {
	s, id, user, _ := behind(t)
	require.Equal(t, "active", s.draft(id, addPhone, 0))
	require.Equal(t, 2, s.open(user))
	// The space is held at 2: it has no room for version 3. Version 4 corrects 3 and waits for nobody; 5 corrects 4.
	require.Equal(t, "active", s.draft(id, addBig, 0))
	free := full(s)
	require.Equal(t, 2, s.open(user))
	require.Contains(t, s.header(user), `"migration_failed":{"version":3,`)
	free()
	require.Equal(t, "active", s.draft(id, addCity, 3))
	require.Equal(t, "active", s.draft(id, strings.ReplaceAll(addCity, "city", "zip"), 4))
	require.Equal(t, []string{"past", "past", "past", "past", "active"}, s.states(id))
	logs := len(s.mem.under("/log/"))
	require.Equal(t, 5, s.open(user))
	require.Len(t, s.mem.under("/log/"), logs+1, "one commit: 3 and 4 are passed over")
	require.Equal(t, "id,name,mail,phone,zip", s.table(user))
}

// A waiting version that is corrected becomes past, and the correcting one takes its place.
func TestCorrects_TheWaitingOne(t *testing.T) {
	s, id, user, _ := behind(t)
	require.Equal(t, "active", s.draft(id, addPhone, 0))
	require.Equal(t, "waiting", s.draft(id, addCity, 0))
	require.Equal(t, "waiting", s.draft(id, addBig, 3))
	require.Equal(t, []string{"past", "active", "past", "waiting"}, s.states(id))
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.Equal(t, []string{"past", "past", "past", "active"}, s.states(id))
	require.Equal(t, 4, s.open(user))
}

func TestCorrects_AnythingElse_Refused(t *testing.T) {
	s, id := versionedWorld(t)
	at := templates + "/" + id + "/versions"
	require.Equal(t, "active", s.draft(id, addPhone, 0))
	for _, n := range []string{"1", "3", "7", "-1"} {
		got := s.do(s.admin, "POST", at, js(with(addCity, `"corrects":`+n)))
		require.Equal(t, "corrects", got.detail(t, "field"), "%s: %s", n, got.body)
	}
	require.Equal(t, 201, s.do(s.admin, "POST", at, js(addCity)).status)
	got := s.do(s.admin, "PATCH", at+"/3", js(with(addCity, `"corrects":1`)))
	require.Equal(t, "corrects", got.detail(t, "field"), "%s", got.body)
	require.Equal(t, 200, s.do(s.admin, "PATCH", at+"/3", js(with(addCity, `"corrects":2`))).status)
}
