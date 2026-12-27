package store

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/stretchr/testify/require"
)

// Every write of the table of templates fails in turn, from the draft to the end of the catch-up: what was done again
// ends in the same place, with the space brought up and nothing of it lost.
func TestVersions_TableFailsAtEachWrite(t *testing.T) {
	for at := 1; ; at++ {
		s, id, user, _ := behind(t)
		table := s.gate.Templates.(*whotest.Templates)
		writes := 0
		table.Before = func(call string) {
			write := slices.Contains([]string{"add_version", "set_steps", "move", "count"}, call)
			if write {
				writes++
			}
			table.SetDown(write && writes == at)
		}
		path := templates + "/" + id + "/versions"
		// Each step is done only when what it makes is not there, as an administrator who looks at the list does.
		run := func() {
			for n, body := range []string{addPhone, addCity} {
				v := strconv.Itoa(n + 2)
				if len(s.states(id)) < n+2 {
					s.do(s.admin, "POST", path, js(body))
				}
				if states := s.states(id); len(states) == n+2 && states[n+1] == "draft" {
					s.do(s.admin, "PATCH", path+"/"+v, js(body))
					s.do(s.admin, "POST", path+"/"+v+"/publish", nil)
				}
			}
			_ = s.gate.CatchUp(t.Context())
		}
		run()
		failedOnce := writes >= at
		table.Before = nil
		table.SetDown(false)
		run()
		require.Equal(t, []string{"past", "past", "active"}, s.states(id), "write %d", at)
		require.Equal(t, 3, s.open(user))
		require.Equal(t, "id,name,mail,phone,city", s.table(user))
		if !failedOnce {
			require.Greater(t, at, 4)
			return
		}
	}
}

func TestCatchUp_OneCopy(t *testing.T) {
	s, id, users := waitingBehind(t, 2)
	lock := cache.Key("muninn", "lock", "catchup", id)
	require.NoError(t, s.gate.Spaces.Cache.Set(t.Context(), lock, "another", time.Minute))
	logs := len(s.mem.under("/log/"))
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.Len(t, s.mem.under("/log/"), logs, "another copy has it")
	require.Equal(t, []string{"past", "active", "waiting"}, s.states(id))
	require.NoError(t, s.gate.Spaces.Cache.Del(t.Context(), lock))
	var both sync.WaitGroup
	for range 2 {
		both.Go(func() { require.NoError(t, s.gate.CatchUp(context.Background())) })
	}
	both.Wait()
	require.Len(t, s.mem.under("/log/"), logs+len(users), "one commit for each space")
}

func TestHint_RewrittenAfterMigration(t *testing.T) {
	s, id, user, _ := behind(t)
	require.Equal(t, "active", s.draft(id, addPhone, 0))
	require.Contains(t, s.header(user), `"version":1}`)
	key := s.header(user)[strings.Index(s.header(user), `"key_sealed"`):strings.Index(s.header(user), `"template"`)]
	require.Equal(t, 2, s.open(user))
	require.Contains(t, s.header(user), `"version":2}`)
	require.Contains(t, s.header(user), key, "the key of the space is the same")
}

func TestSharedSpace_MigratedAtOnce(t *testing.T) {
	s := sections(t)
	made := s.do(s.admin, "POST", templates, js(`{"name":"ref","for":"shared","items":`+safeItems+`}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	id := made.json(t)["id"].(string)
	space := s.do(s.admin, "POST", admin, js(`{"name":"ref","read":"all_users","template_id":"`+id+`"}`))
	require.Equal(t, 201, space.status, "%s", space.body)
	require.Equal(t, "active", s.draft(id, addPhone, 0))
	logs := len(s.mem.under("s/"))
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.Greater(t, len(s.mem.under("s/")), logs, "nobody had to open it")
}

type alerting struct {
	queue.Publisher
	mu     sync.Mutex
	alerts []any
}

func (q *alerting) Publish(ctx context.Context, subject string, actor queue.Actor, data any) error {
	if strings.HasSuffix(subject, "alert.raised") {
		q.mu.Lock()
		q.alerts = append(q.alerts, data)
		q.mu.Unlock()
	}
	return q.Publisher.Publish(ctx, subject, actor, data)
}

func TestFailed_AlertOncePerVersion(t *testing.T) {
	s, id, users := waitingBehind(t, 3)
	q := &alerting{Publisher: s.gate.Queue}
	s.gate.Queue = q
	full(s)
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.Len(t, q.alerts, 1, "three spaces, one version")
	data := q.alerts[0].(map[string]any)["data"].(map[string]any)
	require.Equal(t, map[string]any{"template": id, "version": 2}, data)
	for _, user := range users {
		// Ids, a number and a fixed word: nothing of what the space holds.
		require.Regexp(t, `"migration_failed":\{"version":2,"reason":"too_large"\}\}$`, s.header(user))
	}
}

func TestRetry(t *testing.T) {
	s, id, user, _ := behind(t)
	require.Equal(t, "active", s.draft(id, addBig, 0))
	free := full(s)
	require.Equal(t, 1, s.open(user))
	free()
	require.Equal(t, 1, s.open(user), "left alone for a while")
	_, reader := s.member("reader")
	path := templates + "/" + id + "/versions/2/retry"
	require.Equal(t, 403, s.do(reader, "POST", path, nil).status)
	require.Equal(t, 204, s.do(s.admin, "POST", path, nil).status)
	require.Equal(t, 2, s.open(user))
}

// spaces answers the listing of the spaces from a list that is made once: the memory's own sorts everything it holds
// at each call, which with ten thousand spaces takes longer than the catch-up itself.
type spaces struct {
	*memory
	once sync.Once
	keys []string
}

func (s *spaces) List(ctx context.Context, prefix, after string) ([]blob.Object, error) {
	if prefix != "u/" && prefix != "s/" {
		return s.memory.List(ctx, prefix, after)
	}
	s.once.Do(func() { s.keys = s.under("/space") })
	at, _ := slices.BinarySearch(s.keys, after)
	if at < len(s.keys) && strings.HasPrefix(s.keys[at], prefix) {
		return []blob.Object{{Key: s.keys[at]}}, nil
	}
	return nil, nil
}

func TestCatchUp_10000Spaces_ActiveOnlyWhenAllReachedOrFailed(t *testing.T) {
	if testing.Short() {
		t.Skip("takes long")
	}
	s := sections(t)
	made := s.do(s.admin, "POST", templates, js(`{"name":"small","for":"user","items":[{"path":"a","folder":true}]}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	id := made.json(t)["id"].(string)
	require.Equal(t, 200, s.do(s.admin, "PATCH", templates+"/"+id, js(`{"version":1,"is_default":true}`)).status)
	users := make([]string, 10_000)
	for i := range users {
		users[i] = ids.New("usr")
		s.issuer.User(t, users[i], nil)
		require.Equal(t, 200, s.do(s.issuer.Token(t, map[string]any{"sub": users[i]}), "GET", "/muninn/v1/spaces/me", nil).status)
	}
	s.gate.Spaces.Objects = &spaces{memory: s.mem}
	_, s.admin = s.member("admin")
	note := func(n string) string { return `{"steps":[{"step":"note","path":"` + n + `.md","text":"x"}]}` }
	require.Equal(t, "waiting", func() string { s.draft(id, note("b"), 0); return s.draft(id, note("c"), 0) }())
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.Equal(t, []string{"past", "past", "active"}, s.states(id))
	row := s.do(s.admin, "GET", templates+"/"+id+"/versions", nil).json(t)["versions"].([]any)[1].(map[string]any)
	require.EqualValues(t, 10_000, row["spaces_done"])
}
