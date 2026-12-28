//go:build integration

package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/rqstore"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/rq"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// The store service, its routes of consent and record, and the statements against a real rqlite.
func TestAccess_ConsentOverHTTP(t *testing.T) {
	s := prepare(t)
	stack := testkit.Stack(t)
	store := stack.Cache()
	issuer := testkit.NewIssuer(t, store, clock.System{})
	tenant := envOf(s.env, "ODIN_TENANT_ID")
	issuer.Tenant = tenant
	key, err := sealer.OpenWithTokenFile(stack.Var("ODIN_KEYSERVICE_URL"), stack.KeyServiceTokenFile(), stack.Name())
	require.NoError(t, err)
	secret, err := key.Seal(t.Context(), "odin-muninn-settings", []byte(stack.Var("DEV_OBJECT_STORE_SECRET_KEY")),
		"settings/odin.resource.object_store.secret_key")
	require.NoError(t, err)
	values := map[string]any{"muninn.members.access": "consent"}
	for name, v := range map[string]any{"endpoint": stack.Var("DEV_OBJECT_STORE_ENDPOINT"),
		"region": stack.Var("DEV_OBJECT_STORE_REGION"), "bucket": stack.Var("DEV_OBJECT_STORE_BUCKET"),
		"access_key": stack.Var("DEV_OBJECT_STORE_ACCESS_KEY"), "secret_key": map[string]any{"sealed": secret}, "path_style": true,
		"conditional_writes": true} {
		values["odin.resource.object_store."+name] = v
	}
	entry := map[string]any{}
	for name, v := range values {
		entry[name] = map[string]any{"value": v, "version": 1}
	}
	setEntry(t, store, cache.Key("odin", "settings", product), map[string]any{"v": 1, "values": entry})

	user, member := ids.New("usr"), ids.New("usr")
	issuer.User(t, user, nil)
	stack.Tenant = tenant
	objects := stack.Blob(product)
	t.Cleanup(func() {
		require.NoError(t, store.Del(context.Background(), testkit.UserEntry(user)))
		page, err := objects.List(context.Background(), "", "")
		require.NoError(t, err)
		for _, o := range page {
			require.NoError(t, objects.Delete(context.Background(), o.Key))
		}
		for _, k := range []string{"head", "size"} {
			require.NoError(t, store.Del(context.Background(), cache.Key(product, k, user)))
		}
	})

	s.env = append(s.env, "ODIN_BASE_URL="+issuer.Base, "MUNINN_WORK_DIR="+t.TempDir(),
		"ODIN_HTTP_ADDR="+freeAddress(t), "ODIN_INTERNAL_ADDR="+freeAddress(t))
	s.migrate(t)
	public := envOf(s.env, "ODIN_HTTP_ADDR")
	logs := start(t, s, "store")

	userToken := issuer.Token(t, map[string]any{"sub": user})
	memberToken := issuer.Token(t, map[string]any{"sub": member, "role": "owner"})
	call := func(method, path, token, body string, want int, into any) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+public+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, want, res.StatusCode, "%s %s: %s\n%s", method, path, b, logs.String())
		if into != nil {
			require.NoError(t, json.Unmarshal(b, into))
		}
	}
	type request struct {
		ID, State, Reason string
		Member            struct{ ID string }
		Until             *string `json:"until"`
		Hours             *int64  `json:"hours"`
	}
	var asked, again, answered request
	path := "/muninn/v1/spaces/" + user + "/access/requests"
	call("POST", path, memberToken, `{"reason":"a support case"}`, 201, &asked)
	require.Equal(t, "asked", asked.State)
	call("POST", path, memberToken, `{"reason":"another"}`, 201, &again)
	require.Equal(t, asked.ID, again.ID)
	call("POST", path, userToken, `{"reason":"x"}`, 403, nil)
	call("POST", "/muninn/v1/spaces/"+ids.New("usr")+"/access/requests", memberToken, `{"reason":"x"}`, 404, nil)
	var list struct{ Requests []request }
	call("GET", "/muninn/v1/spaces/me/access/requests", userToken, "", 200, &list)
	require.Len(t, list.Requests, 1)
	require.Equal(t, member, list.Requests[0].Member.ID)
	require.Equal(t, "a support case", list.Requests[0].Reason)
	require.NotNil(t, list.Requests[0].Hours)
	held := *list.Requests[0].Hours
	yes := fmt.Sprintf(`{"answer":"yes","hours":%d}`, held)
	answer := "/muninn/v1/spaces/me/access/requests/" + asked.ID + "/answer"
	call("POST", answer, memberToken, yes, 404, nil)
	call("POST", answer, userToken, `{"answer":"maybe"}`, 400, nil)
	var fault struct {
		Error struct {
			Code    string
			Details struct {
				Field string
				Hours int64
			}
		}
	}
	for _, body := range []string{`{"answer":"yes"}`, `{"answer":"yes","hours":0}`, `{"answer":"yes","hours":169}`,
		`{"answer":"yes","hours":"24"}`, `{"answer":"yes","hours":1.5}`} {
		call("POST", answer, userToken, body, 400, &fault)
		require.Equal(t, "invalid_request", fault.Error.Code, body)
		require.Equal(t, "hours", fault.Error.Details.Field, body)
	}
	other := held%168 + 1
	call("POST", answer, userToken, fmt.Sprintf(`{"answer":"yes","hours":%d}`, other), 409, &fault)
	require.Equal(t, "version_conflict", fault.Error.Code)
	require.Equal(t, held, fault.Error.Details.Hours)
	call("GET", "/muninn/v1/spaces/me/access/requests", userToken, "", 200, &list)
	require.Equal(t, "asked", list.Requests[0].State, "a refused yes changes nothing")
	call("POST", answer, userToken, yes, 200, &answered)
	require.Equal(t, "granted", answered.State)
	require.NotNil(t, answered.Until)
	call("POST", answer, userToken, `{"answer":"yes"}`, 200, nil)
	// A no needs no hours and does not read them; on a given yes it is refused as before.
	call("POST", answer, userToken, `{"answer":"no"}`, 409, nil)
	call("DELETE", "/muninn/v1/spaces/me/access/grants/"+asked.ID, userToken, "", 204, nil)
	call("DELETE", "/muninn/v1/spaces/me/access/grants/"+asked.ID, userToken, "", 204, nil)
	call("DELETE", "/muninn/v1/spaces/me/access/grants/"+ids.New("grt"), userToken, "", 404, nil)
	list.Requests = nil // decoding into the old entries would keep their hours
	call("GET", "/muninn/v1/spaces/me/access/requests", userToken, "", 200, &list)
	require.Equal(t, "ended", list.Requests[0].State)
	require.Nil(t, list.Requests[0].Hours, "only an open request says what a yes would hold for")
	second := issuer.Token(t, map[string]any{"sub": ids.New("usr"), "role": "owner"})
	call("POST", path, second, `{"reason":"a second case"}`, 201, &again)
	call("POST", "/muninn/v1/spaces/me/access/requests/"+again.ID+"/answer", userToken, `{"answer":"no","hours":"any"}`, 200, &answered)
	require.Equal(t, "refused", answered.State)
	var record struct {
		Records []any
		Next    *string `json:"next_cursor"`
	}
	call("GET", "/muninn/v1/spaces/me/access", userToken, "", 200, &record)
	require.Empty(t, record.Records)
	require.Nil(t, record.Next)
	require.NotContains(t, logs.String(), "a support case")

	// SIGTERM answers who waits for a change; it does not wait the minute out with them. Whether the signal comes
	// before the request is taken or after, the answer is the same.
	changes := "/muninn/v1/spaces/me/changes"
	call("GET", changes, userToken, "", 200, nil)
	sent := make(chan struct{})
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { close(sent) }})
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+public+changes+"?wait=60", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+userToken)
	done := make(chan error, 1)
	go func() {
		res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
		if err == nil {
			var b []byte
			if b, err = io.ReadAll(res.Body); err == nil && res.StatusCode != 200 {
				err = fmt.Errorf("%d %s", res.StatusCode, b)
			}
			_ = res.Body.Close()
		}
		done <- err
	}()
	<-sent
	require.NoError(t, logs.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, <-done, logs.String())
}

// envOf is the value that the program would see: the last one given.
func envOf(env []string, name string) string {
	for _, e := range slices.Backward(env) {
		if v, ok := strings.CutPrefix(e, name+"="); ok {
			return v
		}
	}
	return ""
}

type syncBuffer struct {
	mu  sync.Mutex
	b   strings.Builder
	cmd *exec.Cmd // the program that writes it
}

func (s *syncBuffer) add(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.WriteString(line + "\n")
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// start runs a service until the test ends and returns once it is ready. Its log is read line by line, so that
// nothing is waited for by the clock.
func start(t *testing.T, s *setup, service string) *syncBuffer {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), s.program, service)
	cmd.Env = s.env
	pipe, err := cmd.StdoutPipe()
	require.NoError(t, err)
	logs := &syncBuffer{cmd: cmd}
	cmd.Stderr = &logWriter{logs}
	require.NoError(t, cmd.Start())
	lines := bufio.NewScanner(pipe)
	ready := false
	// A service that never gets ready fails here with its log, and does not hold the whole run.
	late := time.AfterFunc(5*time.Minute, func() { _ = cmd.Process.Kill() })
	for !ready && lines.Scan() {
		logs.add(lines.Text())
		ready = strings.Contains(lines.Text(), `"service.ready"`)
	}
	late.Stop()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for lines.Scan() {
			logs.add(lines.Text())
		}
	}()
	t.Cleanup(func() {
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		<-drained
		require.NoError(t, cmd.Wait(), logs.String())
		require.NotContains(t, logs.String(), "DATA RACE")
	})
	require.True(t, ready, logs.String())
	return logs
}

type logWriter struct{ to *syncBuffer }

func (w *logWriter) Write(b []byte) (int, error) {
	w.to.add(string(b))
	return len(b), nil
}

// The statements themselves, against a real rqlite.
func TestAccess_Statements(t *testing.T) {
	s := prepare(t)
	s.migrate(t)
	tenant, ctx := envOf(s.env, "ODIN_TENANT_ID"), t.Context()
	store := rqstore.New(s.db, tenant)
	user, member := ids.New("usr"), ids.New("usr")
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	ask := func(member string) domain.AccessRequest {
		return domain.AccessRequest{ID: ids.New("grt"), User: user, Member: member, Reason: "it's \"here\"",
			State: domain.Asked, AskedAt: at}
	}
	first, err := store.Ask(ctx, ask(member))
	require.NoError(t, err)
	again, err := store.Ask(ctx, ask(member))
	require.NoError(t, err)
	require.Equal(t, first, again, "one open request per member and user")
	_, live, err := store.Live(ctx, user, member, at)
	require.NoError(t, err)
	require.False(t, live, "asked is not granted")
	require.NoError(t, store.Answer(ctx, user, first.ID, domain.Granted, at, at.Add(time.Hour)))
	require.NoError(t, store.Answer(ctx, user, first.ID, domain.Refused, at, time.Time{}))
	got, found, err := store.Get(ctx, user, first.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, domain.Granted, got.State, "only an open request is answered")
	require.Equal(t, at.Add(time.Hour), got.Until)
	newest, answered, found, err := store.Newest(ctx, user, member)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, got, newest)
	require.Equal(t, at, answered)
	_, _, found, err = store.Newest(ctx, user, ids.New("usr"))
	require.NoError(t, err)
	require.False(t, found)
	for name, c := range map[string]struct {
		user, member string
		now          time.Time
		want         bool
	}{"live": {user, member, at.Add(time.Hour - time.Millisecond), true}, "over": {user, member, at.Add(time.Hour), false},
		"another member": {user, ids.New("usr"), at, false}, "another user": {ids.New("usr"), member, at, false}} {
		id, live, err := store.Live(ctx, c.user, c.member, c.now)
		require.NoError(t, err)
		require.Equal(t, c.want, live, name)
		if c.want {
			require.Equal(t, first.ID, id)
		}
	}
	_, live, err = rqstore.New(s.db, ids.New("tnt")).Live(ctx, user, member, at)
	require.NoError(t, err)
	require.False(t, live, "another tenant")
	_, found, err = store.Get(ctx, ids.New("usr"), first.ID)
	require.NoError(t, err)
	require.False(t, found)
	second, err := store.Ask(ctx, ask(member))
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID)
	require.NoError(t, store.Answer(ctx, user, second.ID, domain.Granted, at, at.Add(time.Hour)))
	require.NoError(t, store.End(ctx, user, member, at))
	_, live, err = store.Live(ctx, user, member, at)
	require.NoError(t, err)
	require.False(t, live)
	list, err := store.List(ctx, user, 10)
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.Equal(t, second.ID, list[0].ID, "newest first")
	require.Equal(t, domain.Ended, list[1].State)

	// After a no the same pair waits a day: the one statement that inserts says so, also to two at once.
	pressed := ids.New("usr")
	ask2 := func(when time.Time) (domain.AccessRequest, error) {
		r := ask(pressed)
		r.AskedAt = when
		return store.Ask(ctx, r)
	}
	said, err := ask2(at)
	require.NoError(t, err)
	require.NoError(t, store.Answer(ctx, user, said.ID, domain.Refused, at.Add(time.Hour), time.Time{}))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := ask2(at.Add(2 * time.Hour))
			var e *errs.Error
			if !errors.As(err, &e) || e.Code != "rate_limited" || e.Details["retry_after"] != 23*3600 {
				t.Errorf("asked too soon: %v", err)
			}
		})
	}
	wg.Wait()
	list, err = store.List(ctx, user, 10)
	require.NoError(t, err)
	require.Len(t, list, 3)
	_, err = ask2(at.Add(25*time.Hour - time.Millisecond))
	require.Error(t, err)
	later, err := ask2(at.Add(25 * time.Hour))
	require.NoError(t, err)
	require.NotEqual(t, said.ID, later.ID)

	// What was asked of a deleted user goes, and nothing of another user or of another tenant.
	neighbour := rqstore.New(s.db, ids.New("tnt"))
	_, err = neighbour.Ask(ctx, ask(member))
	require.NoError(t, err)
	near := ask(member)
	near.User = ids.New("usr")
	_, err = store.Ask(ctx, near)
	require.NoError(t, err)
	count := func(of *rqstore.Store, user string) int {
		list, err := of.List(ctx, user, 10)
		require.NoError(t, err)
		return len(list)
	}
	require.Equal(t, []int{4, 1, 1}, []int{count(store, user), count(store, near.User), count(neighbour, user)})
	for range 2 {
		require.NoError(t, store.Forget(ctx, user))
		require.Equal(t, []int{0, 1, 1}, []int{count(store, user), count(store, near.User), count(neighbour, user)})
	}
	// Also what the user asked as a member, with the reason; not what the same member asked in another tenant.
	require.NoError(t, store.Forget(ctx, member))
	require.Equal(t, []int{0, 1}, []int{count(store, near.User), count(neighbour, user)})

	// Deleted users: one row each, however often the message comes, and nothing of another tenant.
	deleted, others := store.DeletedUsers(), neighbour.DeletedUsers()
	known := func(of *rqstore.Store, owner string) bool {
		is, err := of.Deleted(ctx, owner)
		require.NoError(t, err)
		return is
	}
	require.False(t, known(store, user))
	n, _, err := deleted.Waiting(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	require.NoError(t, deleted.Add(ctx, user, at))
	require.NoError(t, deleted.Add(ctx, user, at.Add(time.Hour)))
	require.NoError(t, deleted.Add(ctx, member, at.Add(time.Minute)))
	require.True(t, known(store, user))
	require.False(t, known(neighbour, user))
	n, since, err := deleted.Waiting(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.WithinDuration(t, at, since, time.Millisecond)
	n, _, err = others.Waiting(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	due := func(when time.Time) (out []string) {
		all, err := deleted.Due(ctx, when, 10)
		require.NoError(t, err)
		for _, u := range all {
			out = append(out, fmt.Sprintf("%s %d", u.ID, u.Tries))
		}
		return out
	}
	require.Empty(t, due(at.Add(-time.Second)))
	require.Equal(t, []string{user + " 0"}, due(at))
	require.Equal(t, []string{user + " 0", member + " 0"}, due(at.Add(time.Hour)))
	for range 2 { // two copies that tried the same count one try
		require.NoError(t, deleted.Later(ctx, user, 0, at, at.Add(time.Hour)))
	}
	require.Equal(t, []string{member + " 0"}, due(at.Add(59*time.Minute)))
	require.Equal(t, []string{member + " 0", user + " 1"}, due(at.Add(time.Hour)))
	for range 2 {
		require.NoError(t, others.Done(ctx, user, at))
		require.NoError(t, deleted.Done(ctx, member, at))
	}
	require.Equal(t, []string{user + " 1"}, due(at.Add(time.Hour)))
	require.True(t, known(store, member), "a row that is done is still the proof")
	require.NoError(t, deleted.Later(ctx, member, 0, at, at))
	require.NoError(t, deleted.Add(ctx, member, at.Add(2*time.Hour)))
	require.Equal(t, []string{user + " 1", member + " 0"}, due(at.Add(2*time.Hour)), "told again, done again")
	for of, want := range map[*rqstore.Store]bool{store: true, neighbour: false} {
		is, err := of.DeletedUsers().Known(ctx, member)
		require.NoError(t, err)
		require.Equal(t, want, is)
	}
	// Worked again: only one who is done, never somebody whom no message named, and nobody of another tenant.
	require.NoError(t, store.RemoveAgain(ctx, user, at.Add(5*time.Hour)))
	require.NoError(t, deleted.Done(ctx, member, at))
	require.NoError(t, neighbour.RemoveAgain(ctx, member, at))
	require.NoError(t, store.RemoveAgain(ctx, near.User, at))
	require.Equal(t, []string{user + " 1"}, due(at.Add(9*time.Hour)))
	require.False(t, known(store, near.User))
	for range 2 {
		require.NoError(t, store.RemoveAgain(ctx, member, at.Add(3*time.Hour)))
	}
	require.Equal(t, []string{user + " 1", member + " 0"}, due(at.Add(3*time.Hour)))

	// Shared spaces: what decides, and nothing of a deleted one.
	shared := store.SharedSpaces()
	insert := func(read, write string, deleted any) string {
		id := ids.New("spc")
		_, err := s.db.Exec(ctx, rq.Stmt{SQL: `INSERT INTO muninn_shared_space
			(id, name, read, write, created_by, deleted_at, tenant_id, created_at, updated_at) VALUES (?, ?, ?, ?, 'x', ?, ?, 0, 0)`,
			Args: []any{id, id, read, write, deleted, tenant}})
		require.NoError(t, err)
		return id
	}
	for _, c := range []struct {
		read, write string
		want        domain.SharedSpace
	}{
		{`"all_users"`, `[]`, domain.SharedSpace{Everyone: true}},
		{`["grp_a"]`, `["grp_b"]`, domain.SharedSpace{Read: []string{"grp_a"}, Write: []string{"grp_b"}}},
		{`"nobody"`, `{}`, domain.SharedSpace{}},
	} {
		c.want.ID = insert(c.read, c.write, nil)
		c.want.Name, c.want.Version = c.want.ID, 1
		got, found, err := shared.Get(ctx, c.want.ID)
		require.NoError(t, err)
		require.True(t, found)
		if len(got.Write) == 0 {
			got.Write = nil
		}
		if len(got.Read) == 0 {
			got.Read = nil
		}
		require.Equal(t, c.want, got)
		require.False(t, known(store, c.want.ID))
	}
	gone := insert(`"all_users"`, `[]`, 1)
	require.True(t, known(store, gone))
	require.False(t, known(neighbour, gone))
	require.False(t, known(store, ids.New("spc")), "what no row says is not known")
	// The same for a shared space: only one that is deleted and whose header was removed, and nothing of the others.
	swept := func() []domain.SharedRow {
		rows, err := shared.Rows(ctx)
		require.NoError(t, err)
		return rows
	}
	all := swept()
	require.Len(t, all, 4)
	require.NoError(t, shared.HeaderRemoved(ctx, gone))
	living := swept()
	require.Len(t, living, 3)
	require.NoError(t, neighbour.RemoveAgain(ctx, gone, at))
	for _, row := range living {
		require.NoError(t, store.RemoveAgain(ctx, row.ID, at))
	}
	require.Equal(t, living, swept())
	require.NoError(t, store.RemoveAgain(ctx, gone, at))
	require.Equal(t, all, swept())
	_, found, err = shared.Get(ctx, gone)
	require.NoError(t, err)
	require.False(t, found)
	spaces, err := shared.List(ctx)
	require.NoError(t, err)
	require.Len(t, spaces, 3)
	for _, sp := range spaces {
		require.NotEqual(t, gone, sp.ID)
		require.Equal(t, sp.ID, sp.Name)
	}
}
