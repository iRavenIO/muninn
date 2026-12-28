//go:build integration

package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Many spaces are made from a template with tables at once, and brought up to its next versions at once, by `data`
// when their users come and by `index` when they do not. With MUNINN_MEASURE_LIMIT both services are in a container of
// that much memory, and the system ends neither.
func TestMeasure_Templates(t *testing.T) {
	const users = 16
	s, _, _ := dataSetup(t)
	stack := testkit.Stack(t)
	stack.Tenant = envOf(s.env, "ODIN_TENANT_ID")
	m := &measuring{t: t, s: s, store: stack.Cache(), objects: stack.Blob(product)}
	out, err := exec.Command("go", "build", "-o", s.program, "../../cmd/muninn").CombinedOutput()
	require.NoError(t, err, string(out))
	containers := map[string]*container{}
	if plan := os.Getenv(atOnceLimit); plan != "" {
		for _, service := range []string{"data", "index"} {
			containers[service] = newContainer(t, plan, service, s.program)
		}
	}
	mine := make([]string, users)
	for i := range mine {
		mine[i] = ids.New("usr")
		s.issuer.User(t, mine[i], nil)
	}
	t.Cleanup(func() {
		require.NoError(t, m.store.Del(context.Background(), cache.Key(product, "index", "waiting")))
		for _, u := range mine {
			require.NoError(t, m.store.Del(context.Background(), testkit.UserEntry(u)))
			for _, k := range []string{"head", "size", "shared"} {
				require.NoError(t, m.store.Del(context.Background(), cache.Key(product, k, u)))
			}
		}
	})

	// call sends one request and gives the status and the answer.
	call := func(t *testing.T, method, url, token, body string) (int, map[string]any) {
		req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
		if err != nil {
			t.Error(err)
			return 0, nil
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err) // a service that the system ended answers nothing
			return 0, nil
		}
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		var got map[string]any
		if err == nil && len(b) > 0 {
			err = json.Unmarshal(b, &got)
		}
		if err != nil {
			t.Error(err)
		}
		return res.StatusCode, got
	}
	// admin asks the service `store`, which was started last.
	admin := func(t *testing.T, want int, method, path, body string) map[string]any {
		t.Helper()
		status, got := call(t, method, "http://"+envOfLast(s.env, "ODIN_HTTP_ADDR")+"/muninn/v1/admin/templates"+path,
			s.issuer.Token(t, map[string]any{"sub": ids.New("usr"), "role": "admin"}), body)
		require.Equal(t, want, status, "%v", got)
		return got
	}
	// open has every user ask `data` for the rows of a table at once, again while there is no room, until there are
	// this many: then their space has the version.
	open := func(t *testing.T, rows int) {
		var work sync.WaitGroup
		for _, u := range mine {
			token := s.issuer.Token(t, map[string]any{"sub": u})
			url := m.base + "sql/query"
			work.Go(func() {
				for end := time.Now().Add(3 * time.Minute); ; time.Sleep(time.Second) {
					status, got := call(t, "POST", url, token, `{"file":"data/a.db","sql":"SELECT count(*) FROM t"}`)
					b, err := json.Marshal(got)
					if err != nil {
						t.Error(err)
						return
					}
					if status == http.StatusOK && strings.Contains(string(b), `"rows":[[`+strconv.Itoa(rows)+`]]`) {
						return
					}
					busy := status == http.StatusOK || status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
					if !busy || time.Now().After(end) || strings.Contains(string(b), "never_fits") {
						t.Errorf("%d rows: %d %s", rows, status, b)
						return
					}
				}
			})
		}
		work.Wait()
	}
	// held runs one part with these services, those with a container inside it, and says what the system did there.
	held := func(name string, services []string, f func(t *testing.T)) {
		m.programs = map[string]string{}
		for _, service := range services {
			if c := containers[service]; c != nil {
				c.fresh(t)
				m.programs[service] = c.program
			}
		}
		m.running(name, services, func(t *testing.T, logs map[string]*syncBuffer) {
			f(t)
			for _, service := range services {
				require.NotContains(t, logs[service].String(), "muninn.template.not_applied", service)
				if c := containers[service]; c != nil {
					peak, ended := c.used(t)
					t.Logf("%s: %s in %d MB: peak %d MB, ended %d times", name, service, c.mb, peak>>20, ended)
					require.Zero(t, ended, service)
				}
			}
		})
		m.programs = nil
	}

	// Two tables of 300 kB in each space. Each next version adds a column of the same size and doubles the rows.
	table := func(path string) string {
		return `{"path":"` + path + `","table":["CREATE TABLE t (a BLOB)","INSERT INTO t VALUES (zeroblob(300000))"]}`
	}
	grow := func(column string) string {
		var steps []string
		for _, path := range []string{"data/a.db", "data/b.db"} {
			steps = append(steps, `{"step":"sql","path":"`+path+`","statements":["ALTER TABLE t ADD COLUMN `+column+` BLOB",`+
				`"UPDATE t SET `+column+` = a","INSERT INTO t SELECT * FROM t"],`+
				`"unless":"SELECT 1 FROM pragma_table_info('t') WHERE name = '`+column+`'"}`)
		}
		return `{"steps":[` + strings.Join(steps, ",") + `]}`
	}
	var id string
	held("the template", []string{"data", "store"}, func(t *testing.T) {
		made := admin(t, 201, "POST", "", `{"name":"tables","for":"user","is_default":true,"items":[`+
			table("data/a.db")+`,`+table("data/b.db")+`]}`)
		id = made["id"].(string)
		open(t, 1)
	})
	publish := func(t *testing.T, version, column string) {
		admin(t, 201, "POST", "/"+id+"/versions", grow(column))
		admin(t, 200, "POST", "/"+id+"/versions/"+version+"/publish", "")
		// Every space has the version before, so this one is active at once: the spaces are brought up when it is asked for.
		admin(t, 204, "POST", "/"+id+"/catch-up", "")
	}
	// reached waits until every space is counted as brought up to this version.
	reached := func(t *testing.T, version int) {
		require.Eventually(t, func() bool {
			for _, v := range admin(t, 200, "GET", "/"+id+"/versions", "")["versions"].([]any) {
				row := v.(map[string]any)
				if row["version"] == float64(version) {
					assert.Zero(t, row["spaces_failed"])
					return row["state"] == "active" && row["spaces_done"] == float64(users)
				}
			}
			return false
		}, 5*time.Minute, time.Second)
	}
	held("version 2 by data", []string{"data", "store"}, func(t *testing.T) {
		publish(t, "2", "b")
		open(t, 2)
	})
	held("version 2 is counted", []string{"index", "store"}, func(t *testing.T) { reached(t, 2) })
	held("version 3 by index", []string{"index", "store"}, func(t *testing.T) {
		publish(t, "3", "c")
		reached(t, 3)
	})
	held("after it", []string{"data", "store"}, func(t *testing.T) { open(t, 4) })
}
