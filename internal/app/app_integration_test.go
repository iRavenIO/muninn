//go:build integration

// The migrations fix the names of the tables, so these tests run one after the other. Nothing that was there
// before is changed: a test that finds tables of Muninn does not run.
package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/rq"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

const tables = `SELECT type || ' ' || name || ' ' || COALESCE(sql, '') FROM sqlite_master
	WHERE tbl_name LIKE 'muninn\_%' ESCAPE '\' ORDER BY name`

type setup struct {
	db      *rq.DB
	program string
	env     []string
	// Of dataSetup: its user, and a new token of that user, each good for ten minutes.
	user  string
	token func(*testing.T) string
	// Of dataSetup: who signs the tokens, to make further users.
	issuer *testkit.Issuer
}

// prepare builds the program and gives it empty tables and the two published entries it reads. What the test
// makes is removed, also when it fails.
func prepare(t *testing.T) *setup {
	t.Helper()
	stack := testkit.Stack(t)
	store, token := stack.Cache(), stack.KeyServiceTokenFile()
	stack.Queue()
	leaveNoEvents(t, stack.Var("ODIN_QUEUE_URL"), stack.Tenant)
	db, err := rq.Open(stack.Var("ODIN_MUNINN_DB_URL"))
	require.NoError(t, err)
	if found := read(t, db, tables); len(found) != 0 {
		t.Skipf("NOT RUN: the stack already holds %d tables and indexes of Muninn", len(found))
	}
	t.Cleanup(func() {
		var drop []rq.Stmt
		for _, name := range read(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'muninn\_%' ESCAPE '\'`) {
			drop = append(drop, rq.Stmt{SQL: "DROP TABLE " + name})
		}
		if len(drop) > 0 {
			_, err := db.Exec(context.Background(), drop...)
			require.NoError(t, err)
		}
	})

	entry := cache.Key("odin", "install")
	keepEntry(t, store, entry)
	setEntry(t, store, entry, map[string]any{"v": 1, "state": "installed", "version": "0.0.0", "upgrading_to": "", "tenant": stack.Tenant})
	keepEntry(t, store, cache.Key("odin", "settings", product))
	setEntry(t, store, cache.Key("odin", "settings", product), map[string]any{"v": 1, "values": map[string]any{}})

	s := &setup{db: db, program: filepath.Join(t.TempDir(), product)}
	// With the race detector: a program that touches one thing from two sides at once fails here.
	out, err := exec.Command("go", "build", "-race", "-o", s.program, "../../cmd/muninn").CombinedOutput()
	require.NoError(t, err, string(out))
	s.env = append(os.Environ(), "ODIN_NAME="+stack.Name().String(), "ODIN_TENANT_ID="+stack.Tenant, "ODIN_KEYSERVICE_TOKEN_FILE="+token)
	for _, name := range []string{"ODIN_BASE_URL", "ODIN_MUNINN_DB_URL", "ODIN_CACHE_URL", "ODIN_QUEUE_URL", "ODIN_KEYSERVICE_URL"} {
		s.env = append(s.env, name+"="+stack.Var(name))
	}
	return s
}

func setEntry(t *testing.T, store cache.Client, key string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	require.NoError(t, store.Set(context.Background(), key, string(b), 0))
}

// keepEntry puts the shared entry back as it was, with its time to live, or removes it.
func keepEntry(t *testing.T, store cache.Client, key string) {
	t.Helper()
	ctx := context.Background()
	was, found, err := store.Get(ctx, key)
	require.NoError(t, err)
	got, err := store.Run(ctx, cache.NewScript("return redis.call('PTTL', KEYS[1])"), []string{key})
	require.NoError(t, err)
	left, ok := got.(int64)
	require.True(t, ok, "the time to live cannot be read")
	t.Cleanup(func() {
		if found {
			require.NoError(t, store.Set(ctx, key, was, time.Duration(max(left, 0))*time.Millisecond))
		} else {
			require.NoError(t, store.Del(ctx, key))
		}
	})
}

// read returns the first column of every row.
func read(t *testing.T, db *rq.DB, sql string) []string {
	t.Helper()
	rows, err := db.Query(context.Background(), rq.Strong, rq.Stmt{SQL: sql})
	require.NoError(t, err)
	var out []string
	for rows.Next() {
		var v string
		require.NoError(t, rows.Scan(&v))
		out = append(out, v)
	}
	return out
}

func (s *setup) migrate(t *testing.T) string {
	t.Helper()
	cmd := exec.Command(s.program, Migrate)
	cmd.Env = s.env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func TestMigrate_TwiceIsSame(t *testing.T) {
	s := prepare(t)
	const applied = `SELECT number || ' ' || name || ' ' || applied_at FROM muninn_schema_migration ORDER BY number`
	files, err := filepath.Glob("../../migrations/*.sql")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	require.Contains(t, s.migrate(t), fmt.Sprintf(`"count":%d`, len(files)))
	made, numbers := read(t, s.db, tables), read(t, s.db, applied)
	for _, name := range []string{"shared_space", "template", "template_version", "access_request", "deleted_user"} {
		require.Contains(t, strings.Join(made, "\n"), "table muninn_"+name+" CREATE TABLE")
	}
	require.Contains(t, s.migrate(t), `"count":0`)
	require.Equal(t, made, read(t, s.db, tables))
	require.Equal(t, numbers, read(t, s.db, applied))
}

func TestServices_StartReadyAndStopOnSIGTERM(t *testing.T) {
	s := prepare(t)
	s.migrate(t)
	// The services run at once, so that the drain is waited for once; each has a folder and ports of its own.
	for _, service := range Services {
		t.Run(service, func(t *testing.T) {
			t.Parallel()
			work := t.TempDir()
			left := filepath.Join(work, "table.db")
			require.NoError(t, os.WriteFile(left, []byte("x"), 0o600))
			public, internal := freeAddress(t), freeAddress(t)
			cmd := exec.CommandContext(t.Context(), s.program, service)
			cmd.Env = append(append([]string(nil), s.env...), "MUNINN_WORK_DIR="+work, "ODIN_HTTP_ADDR="+public, "ODIN_INTERNAL_ADDR="+internal)
			pipe, err := cmd.StdoutPipe()
			require.NoError(t, err)
			var faults strings.Builder
			cmd.Stderr = &faults
			require.NoError(t, cmd.Start())
			t.Cleanup(func() { _ = cmd.Process.Kill() })

			// The log is read line by line, so that nothing is waited for by the clock.
			lines := bufio.NewScanner(pipe)
			var log strings.Builder
			for lines.Scan() {
				log.WriteString(lines.Text() + "\n")
				if strings.Contains(lines.Text(), `"service.ready"`) {
					break
				}
			}
			require.Contains(t, log.String(), `"service.ready"`, faults.String())
			require.NoFileExists(t, left)

			status := func(url string) int {
				res, err := http.Get(url)
				require.NoError(t, err)
				require.NoError(t, res.Body.Close())
				return res.StatusCode
			}
			require.Equal(t, http.StatusOK, status("http://"+internal+"/healthz"))
			require.Equal(t, http.StatusOK, status("http://"+internal+"/readyz"))
			require.Equal(t, http.StatusOK, status("http://"+internal+"/metrics"))
			require.Equal(t, http.StatusNotFound, status("http://"+public+"/readyz"))

			require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
			for lines.Scan() {
				log.WriteString(lines.Text() + "\n")
			}
			require.NoError(t, cmd.Wait(), faults.String())
			require.NotContains(t, log.String()+faults.String(), "DATA RACE")
		})
	}
}

// The streams are shared. `migrate` of this program leaves the subjects of the products it does not know of itself: it
// once took those of Vör away, which could then publish no more.
func TestMigrate_KeepsTheSubjectsOfOthers(t *testing.T) {
	s := prepare(t)
	s.migrate(t)

	nc, err := nats.Connect(testkit.Stack(t).Var("ODIN_QUEUE_URL"))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	stream, err := js.Stream(t.Context(), events)
	require.NoError(t, err)
	require.Contains(t, stream.CachedInfo().Config.Subjects, "odin.vor.>")
}
