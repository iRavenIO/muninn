//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

const (
	// measurePlan is one collection that grows: "<numbers>:<items>[@<segment_items>[@<sql.cache_mb>]],...".
	measurePlan = "MUNINN_MEASURE"
	// measureFile keeps what every run measured, one line for each step, so that the tables are made of all runs.
	measureFile = "MUNINN_MEASURE_FILE"

	// held is how many uploads of a step wait until the index service runs again: enough for a merge.
	held = 9
	// lookEvery is the pause of the index service between two looks (internal/index).
	lookEvery = 5 * time.Second
	nearestK  = 10 // items of an answer
)

type measureStep struct{ dimension, items, segmentItems, cacheMB int }

func readPlan(t *testing.T, plan string) (steps []measureStep) {
	t.Helper()
	dimension, list, ok := strings.Cut(plan, ":")
	require.True(t, ok, plan)
	number := func(s string) int {
		n, err := strconv.Atoi(s)
		require.NoError(t, err, plan)
		return n
	}
	for part := range strings.SplitSeq(list, ",") {
		s := measureStep{number(dimension), 0, 5000, 1024}
		for i, v := range strings.Split(part, "@") {
			*[]*int{&s.items, &s.segmentItems, &s.cacheMB}[i] = number(v)
		}
		steps = append(steps, s)
	}
	return steps
}

// measuring is one collection of one user, in the real stores, and the processes that serve it.
type measuring struct {
	t       *testing.T
	s       *setup
	store   cache.Client
	objects *blob.Store
	data    *corpus
	base    string // the address of the user's space in the service that runs
	path    string // of the collection
	batch   int
	firsts  int // how many processes are asked for the first time
	loaded  int
	// programs are other programs to run a service with, such as one that puts it into a container.
	programs map[string]string
}

// How long the services `data` and `index` take over a collection, what memory, and how good the answers are. The
// processes are built as they are released, without the race detector: it would be measured too. The requests go over
// HTTP, the objects are encrypted and lie in the object store of the development stack.
//
// Without MUNINN_MEASURE it does the same with a few items, so that it still works when it is needed.
func TestMeasure_Collections(t *testing.T) {
	plan, file, batch, queries, firsts := os.Getenv(measurePlan), os.Getenv(measureFile), 500, 34, 3
	tiny := plan == ""
	if tiny {
		plan, file, batch, queries, firsts = "16:40@20@64,40", filepath.Join(t.TempDir(), "rows"), 3, 5, 1
	}
	require.NotEmpty(t, file, "%s says where the numbers are kept", measureFile)
	steps := readPlan(t, plan)

	s, _, _ := dataSetup(t)
	stack := testkit.Stack(t)
	stack.Tenant = envOf(s.env, "ODIN_TENANT_ID")
	m := &measuring{t: t, s: s, store: stack.Cache(), objects: stack.Blob(product), batch: batch, firsts: firsts,
		data: newCorpus(steps[0].dimension, queries)}
	forget := func() {
		for _, k := range []string{"waiting", "deleted", "walk", "damaged"} {
			require.NoError(t, m.store.Del(context.Background(), cache.Key(product, "index", k)))
		}
	}
	forget()
	t.Cleanup(func() {
		forget()
		for all := m.list(); len(all) > 0; all = m.list() {
			for _, o := range all {
				require.NoError(t, m.objects.Delete(context.Background(), o.Key))
			}
		}
	})
	// The daily work is not what is measured: the walk of this hour was made.
	require.NoError(t, m.store.Set(t.Context(), cache.Key(product, "index", "walk"), "1", 0))
	out, err := exec.Command("go", "build", "-o", s.program, "../../cmd/muninn").CombinedOutput()
	require.NoError(t, err, string(out))

	for _, step := range steps {
		row := m.step(step)
		require.InDelta(t, 1, row.Recall, 1e-9, "every item is looked at, so every answer is the exact one")
		b, err := json.Marshal(row)
		require.NoError(t, err)
		f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		_, err = f.Write(append(b, '\n'))
		require.NoError(t, err)
		require.NoError(t, f.Close())
		t.Logf("%s", b)
	}
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	var rows []measured
	for line := range strings.Lines(string(b)) {
		var r measured
		require.NoError(t, json.Unmarshal([]byte(line), &r))
		rows = append(rows, r)
	}
	table := measureTables(rows)
	t.Log("\n" + table)
	if tiny {
		require.Contains(t, table, "| 16 | 40 | 20 | 64 |")
		require.Contains(t, table, "| 16 | 40 | 5000 | 1024 |")
		require.Positive(t, rows[0].Merges)
		require.Positive(t, rows[1].QueryPeak)
	}
}

// used is the most memory that a process held, in bytes, and the time of all processors that it took, in milliseconds.
type used struct {
	peak int64
	cpu  float64
}

// running starts the services, runs f, and gives what each of them used until it ended.
func (m *measuring) running(name string, services []string, f func(t *testing.T, logs map[string]*syncBuffer)) map[string]used {
	logs := map[string]*syncBuffer{}
	require.True(m.t, m.t.Run(name, func(t *testing.T) {
		for _, service := range services {
			address := freeAddress(t)
			m.s.env = append(m.s.env, "MUNINN_WORK_DIR="+t.TempDir(), "ODIN_HTTP_ADDR="+address, "ODIN_INTERNAL_ADDR="+freeAddress(t))
			if service == "data" {
				m.base = "http://" + address + "/muninn/v1/spaces/me/"
			}
			program := m.s.program
			if other := m.programs[service]; other != "" {
				m.s.program = other
			}
			logs[service] = start(t, m.s, service)
			m.s.program = program
		}
		f(t, logs)
	}))
	out := map[string]used{}
	for service, l := range logs {
		end := l.cmd.ProcessState
		u, ok := end.SysUsage().(*syscall.Rusage)
		require.True(m.t, ok)
		peak := u.Maxrss
		if runtime.GOOS != "darwin" {
			peak <<= 10
		}
		out[service] = used{peak, float64((end.UserTime() + end.SystemTime()).Milliseconds())}
	}
	return out
}

// send makes a request and says how long the answer took. It gives no answer when the time of the request was over. A
// caller who asks too often waits; that is not counted.
func (m *measuring) send(t *testing.T, method, path string, body []byte) (map[string]any, float64) {
	t.Helper()
	for {
		req, err := http.NewRequestWithContext(t.Context(), method, m.base+path, strings.NewReader(string(body)))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+m.s.token(t))
		began := time.Now()
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		b, err := io.ReadAll(res.Body)
		took := time.Since(began)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		if res.StatusCode == http.StatusTooManyRequests {
			wait, err := strconv.Atoi(res.Header.Get("Retry-After"))
			require.NoError(t, err)
			<-time.After(time.Duration(wait) * time.Second)
			continue
		}
		ms := float64(took.Microseconds()) / 1000
		if res.StatusCode == http.StatusServiceUnavailable && strings.Contains(string(b), "too_slow") {
			return nil, ms
		}
		require.Equal(t, 2, res.StatusCode/100, "%s", b)
		var out map[string]any
		require.NoError(t, json.Unmarshal(b, &out))
		return out, ms
	}
}

// upload brings the collection to so many items and gives the time of each upload. One whose time was over wrote
// nothing and is made again.
func (m *measuring) upload(t *testing.T, items int) (ms []float64) {
	for m.loaded < items {
		n := min(m.batch, items-m.loaded)
		body := m.data.items(m.loaded, n)
		for wrote := false; !wrote; {
			answer, took := m.send(t, "POST", m.path+"/items", body)
			ms, wrote = append(ms, took), answer != nil
		}
		m.loaded += n
	}
	return ms
}

func (m *measuring) about(t *testing.T) (one map[string]any) {
	for one == nil {
		one, _ = m.send(t, "GET", m.path, nil)
	}
	return one
}

func (m *measuring) segments(t *testing.T) int { return int(m.about(t)["segments"].(float64)) }

// wake has the index service look at the space, also when the message about its last commit is still on its way.
func (m *measuring) wake(t *testing.T) {
	require.NoError(t, m.store.SAdd(t.Context(), cache.Key(product, "index", "waiting"), m.s.user))
}

// settle comes after wake. It runs f again and again until the index service has nothing more to do.
func (m *measuring) settle(t *testing.T, f func()) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for ; ; <-tick.C {
		waiting, err := m.store.SMembers(t.Context(), cache.Key(product, "index", "waiting"))
		require.NoError(t, err)
		if len(waiting) == 0 {
			return
		}
		f()
	}
}

// ask makes the query of this number and says whether it was answered in time. An answer is the exact one, as every
// item is looked at.
func (m *measuring) ask(t *testing.T, row *measured, n int) (ms float64) {
	n %= len(m.data.queries)
	answer, ms := m.send(t, "POST", m.path+"/query", m.data.query(n, nearestK))
	if answer == nil {
		row.Late++
		return ms
	}
	var got []string
	for _, i := range answer["items"].([]any) {
		got = append(got, i.(map[string]any)["id"].(string))
	}
	require.Len(t, got, nearestK)
	row.recalls = append(row.recalls, m.data.recall(n, got))
	return ms
}

func (m *measuring) step(p measureStep) measured {
	row := measured{Dimension: p.dimension, Items: p.items, SegmentItems: p.segmentItems, CacheMB: p.cacheMB,
		At: time.Now().UTC().Format(time.RFC3339), LoadBefore: loadAverage()}
	name := fmt.Sprintf("%dx%d@%d@%d", p.items, p.dimension, p.segmentItems, p.cacheMB)
	m.set(map[string]any{"muninn.space.max_mb": 1 << 20, "muninn.vectors.segment_items": p.segmentItems, "muninn.sql.cache_mb": p.cacheMB})

	again := m.loaded == p.items // only the bounds are others: the segments are merged up to them
	var index *syncBuffer
	merged := func(u used) (began, ended time.Time) {
		row.MergePeak, row.MergeCPU = u.peak, u.cpu
		if began, ended, row.Merges = merging(m.t, index.String()); row.Merges > 0 {
			row.MergeMS = float64(ended.Sub(began).Milliseconds())
		}
		return began, ended
	}
	if again {
		_ = m.running(name+" before", []string{"data"}, func(t *testing.T, _ map[string]*syncBuffer) { row.Before = m.segments(t) })
		m.wake(m.t)
	}
	use := m.running(name+" adding", []string{"data", "index"}, func(t *testing.T, logs map[string]*syncBuffer) {
		index = logs["index"]
		if m.path == "" {
			one, _ := m.send(t, "POST", "collections", fmt.Appendf(nil, `{"path":"a","dimension":%d}`, p.dimension))
			m.path = "collections/" + one["id"].(string)
		}
		if !again {
			if row.Upload = m.upload(t, max(m.loaded, p.items-held*m.batch)); len(row.Upload) > 0 {
				m.wake(t)
			}
		}
		m.settle(t, func() {})
		row.After = m.segments(t)
	})
	row.UploadPeak = use["data"].peak
	if len(row.Upload) > 0 {
		row.UploadCPU = use["data"].cpu / float64(len(row.Upload))
	}
	if again {
		merged(use["index"])
	} else {
		// The last uploads lie there when the index service comes, so that its work has a beginning, and somebody asks.
		use = m.running(name+" merging", []string{"data"}, func(t *testing.T, _ map[string]*syncBuffer) {
			row.Upload = append(row.Upload, m.upload(t, p.items)...)
			row.Before = m.segments(t)
		})
		row.UploadPeak = max(row.UploadPeak, use["data"].peak)
		m.wake(m.t)
		type asked struct {
			at time.Time
			ms float64
		}
		var all []asked
		use = m.running(name+" merging and asking", []string{"data", "index"}, func(t *testing.T, logs map[string]*syncBuffer) {
			index = logs["index"]
			m.settle(t, func() {
				at := time.Now()
				all = append(all, asked{at, m.ask(t, &row, len(all))})
			})
			row.After = m.segments(t)
		})
		began, ended := merged(use["index"])
		for _, a := range all {
			if !a.at.Before(began) && a.at.Before(ended) {
				row.During = append(row.During, a.ms)
			}
		}
	}

	for n := range m.firsts + 1 {
		use = m.running(fmt.Sprintf("%s asking %d", name, n), []string{"data"}, func(t *testing.T, _ map[string]*syncBuffer) {
			// The process has the space open and knows which collection it is, and has read no segment.
			m.send(t, "GET", "collections", nil)
			if n < m.firsts {
				row.First = append(row.First, m.ask(t, &row, n))
				return
			}
			one := m.about(t) // reads the segments once, as a first query does
			for q := range m.data.queries {
				row.Later = append(row.Later, m.ask(t, &row, q))
			}
			require.EqualValues(t, p.items, one["items"])
			row.Segments, row.Bytes = int(one["segments"].(float64)), int64(one["bytes"].(float64))
		})
		row.QueryPeak = max(row.QueryPeak, use["data"].peak)
		if n < m.firsts {
			// Its start is among it: a tenth of a second.
			row.FirstCPU = append(row.FirstCPU, use["data"].cpu)
		} else {
			// The start and the reading of the ids are less than what a process took that was asked once.
			row.QueryCPU = max(0, use["data"].cpu-part(row.FirstCPU, 0.5)) / float64(len(m.data.queries))
		}
	}
	for _, r := range row.recalls {
		row.Recall += r / float64(len(row.recalls))
	}
	for range m.firsts {
		row.Fetch = append(row.Fetch, m.fetch(row.Bytes))
	}
	for _, o := range m.list() {
		row.Stored += o.Size
	}
	row.LoadAfter = loadAverage()
	return row
}

// set changes the published settings, which a process reads when it starts.
func (m *measuring) set(values map[string]any) {
	key := cache.Key("odin", "settings", product)
	b, found, err := m.store.Get(m.t.Context(), key)
	require.NoError(m.t, err)
	require.True(m.t, found)
	var published struct {
		V      int                       `json:"v"`
		Values map[string]map[string]any `json:"values"`
	}
	require.NoError(m.t, json.Unmarshal([]byte(b), &published))
	for name, v := range values {
		published.Values[name] = map[string]any{"value": v, "version": 1}
	}
	setEntry(m.t, m.store, key, published)
}

// merging reads from the log of the index service when its first look began, when the last merge ended, and how many
// there were. The service makes its first look one pause after its start.
func merging(t *testing.T, log string) (began, ended time.Time, merges int) {
	t.Helper()
	for line := range strings.Lines(log) {
		var e struct {
			Time time.Time `json:"time"`
			Msg  string    `json:"msg"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &e), line)
		switch e.Msg {
		case "service.ready":
			began = e.Time.Add(lookEvery)
		case "muninn.index.merged":
			ended, merges = e.Time, merges+1
		case "muninn.index.merge_too_large", "muninn.index.collection_failed", "muninn.index.space_failed":
			t.Errorf("the index service failed: %s", line)
		}
	}
	return began, ended, merges
}

// list gives every object of this tenant.
func (m *measuring) list() (all []blob.Object) {
	for after := ""; ; {
		page, err := m.objects.List(context.Background(), "", after)
		require.NoError(m.t, err)
		if all = append(all, page...); len(page) < 1000 {
			return all
		}
		after = page[len(page)-1].Key
	}
}

// fetch reads the newest objects of so many bytes, 8 at once, and does nothing with them. It is what a query spends at
// least on the store.
func (m *measuring) fetch(bytes int64) float64 {
	all := slices.DeleteFunc(m.list(), func(o blob.Object) bool { return !strings.Contains(o.Key, "/v/") })
	slices.SortFunc(all, func(a, b blob.Object) int { return b.Modified.Compare(a.Modified) })
	next := make(chan string, len(all))
	for _, o := range all {
		if bytes <= 0 {
			break
		}
		next <- o.Key
		bytes -= o.Size
	}
	close(next)
	began := time.Now()
	var work sync.WaitGroup
	for range 8 {
		work.Go(func() {
			for key := range next {
				body, err := m.objects.Get(context.Background(), key)
				if err == nil {
					_, err = io.Copy(io.Discard, body)
					_ = body.Close()
				}
				if err != nil {
					m.t.Error(err)
				}
			}
		})
	}
	work.Wait()
	return float64(time.Since(began).Microseconds()) / 1000
}

var loadForm = regexp.MustCompile(`load averages?: *([0-9.]+)`)

// loadAverage is that of the last minute, 0 where it cannot be read.
func loadAverage() float64 {
	b, _ := exec.Command("uptime").Output()
	if found := loadForm.FindSubmatch(b); found != nil {
		n, _ := strconv.ParseFloat(string(found[1]), 64)
		return n
	}
	return 0
}
