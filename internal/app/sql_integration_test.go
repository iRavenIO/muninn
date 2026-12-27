//go:build integration

package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// sending is a request to the running service: the method, the path in the user's own space, and the body. wrote, if
// set, is closed when the request is on its way. It gives the status and the body.
type sending func(method, path, body string, wrote chan struct{}) (int, string, error)

// dataSetup prepares the real stores for the service `data` and one user. nothingLeft holds the folders that the
// process may write to empty.
// migrateFirst, if set, makes the tables before the program of this build does.
var migrateFirst func(*testing.T, *setup)

func dataSetup(t *testing.T) (s *setup, send sending, nothingLeft func()) {
	t.Helper()
	s = prepare(t)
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
	entry := map[string]any{"muninn.sql.query_ms": map[string]any{"value": 1500, "version": 1}}
	for name, v := range map[string]any{"endpoint": stack.Var("DEV_OBJECT_STORE_ENDPOINT"),
		"region": stack.Var("DEV_OBJECT_STORE_REGION"), "bucket": stack.Var("DEV_OBJECT_STORE_BUCKET"),
		"access_key": stack.Var("DEV_OBJECT_STORE_ACCESS_KEY"), "secret_key": map[string]any{"sealed": secret},
		"path_style": true, "conditional_writes": true} {
		entry["odin.resource.object_store."+name] = map[string]any{"value": v, "version": 1}
	}
	setEntry(t, store, cache.Key("odin", "settings", product), map[string]any{"v": 1, "values": entry})
	user := ids.New("usr")
	issuer.User(t, user, nil)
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
	work, temporary := t.TempDir(), t.TempDir()
	s.env = append(s.env, "ODIN_BASE_URL="+issuer.Base, "MUNINN_WORK_DIR="+work, "TMPDIR="+temporary,
		"ODIN_HTTP_ADDR="+freeAddress(t), "ODIN_INTERNAL_ADDR="+freeAddress(t))
	if migrateFirst != nil {
		migrateFirst(t, s)
	}
	s.migrate(t)
	s.issuer = issuer
	s.user, s.token = user, func(t *testing.T) string { return issuer.Token(t, map[string]any{"sub": user}) }
	public, token := envOf(s.env, "ODIN_HTTP_ADDR"), s.token(t)
	send = func(method, path, body string, wrote chan struct{}) (int, string, error) {
		ctx := context.Background()
		if wrote != nil {
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { close(wrote) }})
		}
		req, err := http.NewRequestWithContext(ctx, method, "http://"+public+"/muninn/v1/spaces/me/"+path, strings.NewReader(body))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		return res.StatusCode, string(b), err
	}
	return s, send, func() {
		for _, folder := range []string{work, temporary} {
			left, err := os.ReadDir(folder)
			require.NoError(t, err)
			require.Empty(t, left)
		}
	}
}

// The service `data` as a process against the real stores: tables, and what becomes of a statement and of the opened
// file when the process is told to stop, and when it is killed.
func TestSQL_AsAProcess(t *testing.T) {
	s, ask, nothingLeft := dataSetup(t)
	send := func(path, body string, wrote chan struct{}) (int, string, error) {
		return ask("POST", "sql/"+path, body, wrote)
	}
	const endless = `{"file":"a.db","sql":"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT count(*) FROM n, t"}`

	// Killed while a statement runs: nothing of the file was ever on the disk.
	hard := exec.Command(s.program, "data")
	hard.Env = s.env
	pipe, err := hard.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, hard.Start())
	ready := make([]byte, 0, 4096)
	for part := make([]byte, 512); !strings.Contains(string(ready), `"service.ready"`); {
		n, err := pipe.Read(part)
		require.NoError(t, err, "%s", ready)
		ready = append(ready, part[:n]...)
	}
	go func() { _, _ = io.Copy(io.Discard, pipe) }()
	status, body, err := send("create", `{"path":"a.db","statements":[{"sql":"CREATE TABLE t(a)"},{"sql":"INSERT INTO t VALUES ('secretvalue')"}]}`, nil)
	require.NoError(t, err)
	require.Equal(t, 201, status, body)
	status, body, err = send("query", endless, nil)
	require.NoError(t, err)
	require.Equal(t, 408, status, body)
	wrote, done := make(chan struct{}), make(chan error, 1)
	go func() {
		_, _, err := send("query", endless, wrote)
		done <- err
	}()
	<-wrote
	require.NoError(t, hard.Process.Kill())
	require.Error(t, <-done)
	var ended *exec.ExitError
	require.ErrorAs(t, hard.Wait(), &ended)
	nothingLeft()

	// Told to stop: the statement that runs still gets its answer, and what it read is gone.
	logs := start(t, s, "data")
	status, body, err = send("exec", `{"file":"a.db","base":1,"statements":[{"sql":"INSERT INTO t VALUES (?)","params":["more"]}]}`, nil)
	require.NoError(t, err)
	require.Equal(t, 200, status, "%s\n%s", body, logs.String())
	status, body, err = send("query", `{"file":"a.db","sql":"SELECT a FROM t"}`, nil)
	require.NoError(t, err)
	require.Equal(t, 200, status, body)
	var got struct{ Rows [][]string }
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	require.Equal(t, [][]string{{"secretvalue"}, {"more"}}, got.Rows)
	wrote = make(chan struct{})
	go func() {
		status, body, err := send("query", endless, wrote)
		if err == nil && status != 408 {
			err = errors.New(body)
		}
		done <- err
	}()
	<-wrote
	require.NoError(t, logs.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, <-done, logs.String())
	t.Cleanup(nothingLeft)
	require.NotContains(t, logs.String(), "secretvalue")
	require.NotContains(t, logs.String(), "RECURSIVE")
}
