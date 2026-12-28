//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

const (
	// atOncePlan is one collection that grows: "<numbers>:<items>,...". Without it nothing is measured.
	atOncePlan = "MUNINN_MEASURE_ATONCE"

	searches = 200 // of one case
	callers  = 32  // users of the shared space
)

// atOnceRow is what one case gave. Times are in milliseconds, of the answered searches; memory is in bytes.
type atOnceRow struct {
	Dimension int            `json:"dimension"`
	Items     int            `json:"items"`
	Segments  int            `json:"segments"`
	Bytes     int64          `json:"bytes"`
	AtOnce    int            `json:"at_once"`
	OneCaller bool           `json:"one_caller"`
	Sent      int            `json:"sent"`
	Answered  int            `json:"answered"`
	Refused   int            `json:"refused"`
	Outcomes  map[string]int `json:"outcomes"` // every status, with the code and reason of an error
	Median    float64        `json:"median"`
	P95       float64        `json:"p95"`
	Peak      int64          `json:"peak"`
	Seconds   float64        `json:"seconds"`
	Times     []float64      `json:"times"`
	Wrong     int            `json:"wrong"` // answers that are not the exact nearest

	// In a container only.
	Limit  int      `json:"limit,omitempty"`  // MB
	Start  int64    `json:"start,omitempty"`  // memory of the process before the first request
	First  string   `json:"first,omitempty"`  // the answer to one search before those that are counted
	Ended  int      `json:"ended,omitempty"`  // how often the system ended the service
	Memory []string `json:"memory,omitempty"` // what the service said of its memory
	// AtPeak is where the memory was when the group held the most, in bytes.
	AtPeak map[string]int64 `json:"at_peak,omitempty"`
}

// What a server holds when several search one large collection at once. The collection lies in a shared space, and
// each search that runs at the same time is made by another user: one caller alone may have 4 requests at once. The
// service `data` is a new process for each case, so that the highest memory is that of the case.
func TestMeasure_AtOnce(t *testing.T) {
	plan, file := os.Getenv(atOncePlan), os.Getenv(measureFile)
	if plan == "" {
		t.Skipf("NOT RUN: %s is not set", atOncePlan)
	}
	require.NotEmpty(t, file, "%s says where the numbers are kept", measureFile)
	number, list, ok := strings.Cut(plan, ":")
	require.True(t, ok, plan)
	dimension, err := strconv.Atoi(number)
	require.NoError(t, err, plan)
	var sizes []int
	for v := range strings.SplitSeq(list, ",") {
		n, err := strconv.Atoi(v)
		require.NoError(t, err, plan)
		sizes = append(sizes, n)
	}

	s, _, _ := dataSetup(t)
	stack := testkit.Stack(t)
	stack.Tenant = envOf(s.env, "ODIN_TENANT_ID")
	m := &measuring{t: t, s: s, store: stack.Cache(), objects: stack.Blob(product), batch: 500,
		data: newCorpus(dimension, 34)}
	out, err := exec.Command("go", "build", "-o", s.program, "../../cmd/muninn").CombinedOutput()
	require.NoError(t, err, string(out))
	if other := os.Getenv(atOnceProgram); other != "" {
		out, err := exec.Command("cp", other, s.program).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	var limited, indexed *container
	if plan := os.Getenv(atOnceLimit); plan != "" {
		limited, indexed = newContainer(t, plan, "data", s.program), newContainer(t, plan, "index", s.program)
	}

	// The writer is in a group that may write; every user may read.
	group, writer := ids.New("grp"), s.user
	keepEntry(t, m.store, cache.Key("heimdall", "groups"))
	setEntry(t, m.store, cache.Key("heimdall", "groups"), map[string]any{"v": 1, "groups": []string{group}})
	s.issuer.User(t, writer, map[string]any{"groups": []string{group}})
	s.token = func(t *testing.T) string {
		return s.issuer.Token(t, map[string]any{"sub": writer, "groups": []string{group}})
	}
	users := make([]string, callers)
	for i := range users {
		users[i] = ids.New("usr")
		s.issuer.User(t, users[i], nil)
	}
	var space string
	forget := func() {
		for _, k := range []string{"waiting", "deleted", "walk", "damaged"} {
			require.NoError(t, m.store.Del(context.Background(), cache.Key(product, "index", k)))
		}
	}
	forget()
	t.Cleanup(func() {
		forget()
		for _, u := range users {
			require.NoError(t, m.store.Del(context.Background(), testkit.UserEntry(u)))
		}
		for _, k := range []string{"head", "size", "shared"} {
			require.NoError(t, m.store.Del(context.Background(), cache.Key(product, k, space)))
		}
		for all := m.list(); len(all) > 0; all = m.list() {
			for _, o := range all {
				require.NoError(t, m.objects.Delete(context.Background(), o.Key))
			}
		}
	})
	require.NoError(t, m.store.Set(t.Context(), cache.Key(product, "index", "walk"), "1", 0))
	m.set(map[string]any{"muninn.shared.max_mb": 1 << 20})

	// shared turns the address of the writer's own space, which running gives, into that of the shared one.
	shared := func() { m.base = strings.Replace(m.base, "/spaces/me/", "/spaces/"+space+"/", 1) }
	m.running("making the space", []string{"store"}, func(t *testing.T, _ map[string]*syncBuffer) {
		address := envOfLast(m.s.env, "ODIN_HTTP_ADDR")
		req, err := http.NewRequestWithContext(t.Context(), "POST", "http://"+address+"/muninn/v1/admin/shared",
			strings.NewReader(`{"name":"measure","read":"all_users","write":["`+group+`"]}`))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+s.issuer.Token(t, map[string]any{"sub": ids.New("usr"), "role": "admin"}))
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, res.StatusCode, "%s", b)
		var made struct{ ID string }
		require.NoError(t, json.Unmarshal(b, &made))
		space = made.ID
	})

	var rows []atOnceRow
	for _, items := range sizes {
		if limited == nil {
			m.running(fmt.Sprintf("%d adding", items), []string{"data", "index"}, func(t *testing.T, _ map[string]*syncBuffer) {
				shared()
				if m.path == "" {
					one, _ := m.send(t, "POST", "collections", fmt.Appendf(nil, `{"path":"a","dimension":%d}`, dimension))
					m.path = "collections/" + one["id"].(string)
				}
				m.upload(t, items)
				require.NoError(t, m.store.SAdd(t.Context(), cache.Key(product, "index", "waiting"), space))
				m.settle(t, func() {})
			})
		} else {
			b, err := json.Marshal(m.grow(t, indexed, items, space, shared))
			require.NoError(t, err)
			t.Logf("index %s", b)
			require.NoError(t, os.WriteFile(fmt.Sprintf("%s.index-%d", file, items), b, 0o600))
		}
		var segments int
		var size int64
		if limited != nil {
			// Asked without the limit: the service inside it may be ended.
			m.running(fmt.Sprintf("%d describing", items), []string{"data"}, func(t *testing.T, _ map[string]*syncBuffer) {
				shared()
				about := m.about(t)
				require.EqualValues(t, items, about["items"])
				segments, size = int(about["segments"].(float64)), int64(about["bytes"].(float64))
			})
		}
		type one struct {
			atOnce    int
			oneCaller bool
		}
		cases := []one{{1, false}, {8, false}, {32, false}, {8, true}, {32, true}}
		if limited != nil {
			cases = []one{{1, false}, {8, false}}
		}
		for _, c := range cases {
			row := atOnceRow{Dimension: dimension, Items: items, AtOnce: c.atOnce, OneCaller: c.oneCaller, Sent: searches, Outcomes: map[string]int{}}
			if c.oneCaller {
				row.Sent = c.atOnce // once, all together
			}
			var peak int64
			if limited != nil {
				limited.fresh(t)
				m.programs = map[string]string{"data": limited.program}
				row.Limit, row.Segments, row.Bytes = limited.mb, segments, size
			}
			m.running(fmt.Sprintf("%d asking %d %v", items, c.atOnce, c.oneCaller), []string{"data"}, func(t *testing.T, logs map[string]*syncBuffer) {
				shared()
				if limited != nil {
					row.Start, _ = limited.used(t)
					first := atOnceRow{AtOnce: 1, Sent: 1, Outcomes: map[string]int{}}
					m.search(t, &first, users)
					row.First = strings.Join(slices.Collect(maps.Keys(first.Outcomes)), "")
					atPeak := limited.sample(t, envOfLast(m.s.env, "ODIN_INTERNAL_ADDR"))
					m.search(t, &row, users)
					row.AtPeak = atPeak()
					peak, row.Ended = limited.used(t)
					for line := range strings.Lines(logs["data"].String()) {
						if strings.Contains(line, `"memory.`) {
							row.Memory = append(row.Memory, strings.TrimSpace(line))
						}
					}
					return
				}
				// Not counted: the process reads the ids of every segment, and one search shows that it answers.
				about := m.about(t)
				require.EqualValues(t, items, about["items"])
				row.Segments, row.Bytes = int(about["segments"].(float64)), int64(about["bytes"].(float64))
				var warm measured
				m.ask(t, &warm, 0)
				m.search(t, &row, users)
				peak = highest(t, logs["data"].cmd.Process.Pid)
			})
			m.programs = nil
			row.Peak = peak
			if len(row.Times) > 0 {
				row.Median, row.P95 = part(row.Times, 0.5), part(row.Times, 0.95)
			}
			rows = append(rows, row)
			b, err := json.Marshal(row)
			require.NoError(t, err)
			f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			require.NoError(t, err)
			_, err = f.Write(append(b, '\n'))
			require.NoError(t, err)
			require.NoError(t, f.Close())
			row.Times = nil
			b, err = json.Marshal(row)
			require.NoError(t, err)
			t.Logf("%s", b)
			t.Log("\n" + atOnceTables(rows))
			if limited != nil {
				t.Log("\n" + limitTable(rows))
			}
			require.Zero(t, row.Wrong, "every item is looked at, so every answer is the exact one")
		}
	}
}

// search sends row.Sent searches, row.AtOnce of them at a time: each sends the next when its last was answered, or
// refused. Nothing is sent again.
func (m *measuring) search(t *testing.T, row *atOnceRow, users []string) {
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: callers}, Timeout: 5 * time.Minute}
	defer client.CloseIdleConnections()
	next := make(chan int, row.Sent)
	for n := range row.Sent {
		next <- n
	}
	close(next)
	var mu sync.Mutex
	var work sync.WaitGroup
	began := time.Now()
	for i := range row.AtOnce {
		user := users[i]
		if row.OneCaller {
			user = users[0]
		}
		work.Go(func() {
			for n := range next {
				n %= len(m.data.queries)
				outcome, ms, got := "no answer", 0.0, []string(nil)
				req, err := http.NewRequestWithContext(t.Context(), "POST", m.base+m.path+"/query", strings.NewReader(string(m.data.query(n, nearestK))))
				if err == nil {
					// Signed for each request: a case may take longer than a token is good.
					req.Header.Set("Authorization", "Bearer "+m.s.issuer.Token(t, map[string]any{"sub": user}))
					sent := time.Now()
					var res *http.Response
					if res, err = client.Do(req); err == nil {
						var b []byte
						b, err = io.ReadAll(res.Body)
						ms = float64(time.Since(sent).Microseconds()) / 1000
						_ = res.Body.Close()
						var answer struct {
							Items []struct{ ID string }
							Error struct {
								Code    string
								Details struct{ Reason string }
							}
						}
						_ = json.Unmarshal(b, &answer)
						outcome = strings.TrimSpace(fmt.Sprintf("%d %s %s", res.StatusCode, answer.Error.Code, answer.Error.Details.Reason))
						for _, i := range answer.Items {
							got = append(got, i.ID)
						}
					}
				}
				mu.Lock()
				if err != nil {
					t.Log(err)
				}
				row.Outcomes[outcome]++
				switch {
				case outcome == "200":
					row.Answered++
					row.Times = append(row.Times, ms)
					if len(got) != nearestK || m.data.recall(n, got) != 1 {
						row.Wrong++
					}
				case strings.HasPrefix(outcome, "429"), outcome == "503 store_unavailable busy":
					row.Refused++
				}
				mu.Unlock()
			}
		})
	}
	work.Wait()
	row.Seconds = time.Since(began).Seconds()
}

// highest is the most memory that the process held so far, in bytes, as Linux says it in VmHWM. What the system says
// of a child that ended may hold the memory of its parent, so it is not asked.
func highest(t *testing.T, pid int) int64 {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	require.NoError(t, err)
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			kb, err := strconv.ParseInt(strings.Fields(v)[0], 10, 64)
			require.NoError(t, err)
			return kb << 10
		}
	}
	t.Fatal("no VmHWM")
	return 0
}

// envOfLast is the value that a process gets: the last of the name.
func envOfLast(env []string, name string) string {
	for _, v := range slices.Backward(env) {
		if value, ok := strings.CutPrefix(v, name+"="); ok {
			return value
		}
	}
	return ""
}

func atOnceTables(rows []atOnceRow) string {
	var many, one strings.Builder
	many.WriteString("| Items | Segments | At once | Searches | Answered | Refused | Other | Half within | 95 of 100 within | Highest memory of `data` |\n|---|---|---|---|---|---|---|---|---|---|\n")
	one.WriteString("| Items | Sent together by one user | Answered | Refused |\n|---|---|---|---|\n")
	for _, r := range rows {
		if r.OneCaller {
			fmt.Fprintf(&one, "| %d | %d | %d | %d |\n", r.Items, r.Sent, r.Answered, r.Refused)
			continue
		}
		half, most := "none", "none"
		if r.Answered > 0 {
			half, most = fmt.Sprintf("%.0f ms", r.Median), fmt.Sprintf("%.0f ms", r.P95)
		}
		fmt.Fprintf(&many, "| %d | %d | %d | %d | %d | %d | %d | %s | %s | %.0f MB |\n", r.Items, r.Segments, r.AtOnce, r.Sent,
			r.Answered, r.Refused, r.Sent-r.Answered-r.Refused, half, most, float64(r.Peak)/(1<<20))
	}
	others := map[string]int{}
	for _, r := range rows {
		maps.Copy(others, r.Outcomes)
	}
	return many.String() + "\n" + one.String() + "\nAnswers seen: " + strings.Join(slices.Sorted(maps.Keys(others)), ", ") + "\n"
}

func limitTable(rows []atOnceRow) string {
	var b strings.Builder
	b.WriteString("| Limit | Items | At once | Searches | Answered | Refused | Other | Ended | First | Memory at start | Highest memory |\n|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range rows {
		ended := "no"
		if r.Ended > 0 {
			ended = "**yes**"
		}
		fmt.Fprintf(&b, "| %d MB | %d | %d | %d | %d | %d | %d | %s | %s | %.0f MB | %.0f MB |\n", r.Limit, r.Items, r.AtOnce, r.Sent,
			r.Answered, r.Refused, r.Sent-r.Answered-r.Refused, ended, r.First, float64(r.Start)/(1<<20), float64(r.Peak)/(1<<20))
	}
	return b.String()
}
