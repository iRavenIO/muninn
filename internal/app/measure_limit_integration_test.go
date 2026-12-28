//go:build integration

package app

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/cache"

	"github.com/stretchr/testify/require"
)

const (
	// atOnceLimit puts the service `data` of TestMeasure_AtOnce, and `index` while the collection grows, each into a
	// container of this many MB of memory. It needs Linux with cgroup version 2 and sudo without a password.
	atOnceLimit = "MUNINN_MEASURE_LIMIT"
	// atOnceProgram is another build of muninn to be measured, such as the one before a change.
	atOnceProgram = "MUNINN_MEASURE_PROGRAM"
)

// container is the limit that a measured service gets.
type container struct {
	mb      int
	group   string // of cgroup
	program string // the wrapper that runs muninn inside the limit
}

// newContainer writes the wrapper. It runs muninn as a child in the group and ends well also when the system ended the
// child, so that the measurement goes on and says it.
func newContainer(t *testing.T, plan, service, program string) *container {
	t.Helper()
	mb, err := strconv.Atoi(plan)
	require.NoError(t, err, plan)
	c := &container{mb: mb, group: "/sys/fs/cgroup/muninn-" + service, program: filepath.Join(t.TempDir(), "limited")}
	script := fmt.Sprintf(`#!/bin/sh
echo $$ | sudo tee %s/cgroup.procs >/dev/null || exit 1
%q "$@" &
child=$!
trap 'kill -TERM $child 2>/dev/null' TERM
while kill -0 $child 2>/dev/null; do wait $child; done
exit 0
`, c.group, program)
	require.NoError(t, os.WriteFile(c.program, []byte(script), 0o700))
	return c
}

// fresh makes the group anew, without swap, so that its highest memory is that of one case.
func (c *container) fresh(t *testing.T) {
	t.Helper()
	script := fmt.Sprintf("if [ -d %[1]s ]; then rmdir %[1]s; fi && mkdir %[1]s && echo %[2]dM >%[1]s/memory.max && echo 0 >%[1]s/memory.swap.max",
		c.group, c.mb)
	out, err := exec.Command("sudo", "sh", "-c", script).CombinedOutput()
	require.NoError(t, err, string(out))
}

// used gives the highest memory of the group, and how many of its processes the system ended for it.
func (c *container) used(t *testing.T) (peak int64, ended int) {
	t.Helper()
	b, err := os.ReadFile(c.group + "/memory.peak")
	require.NoError(t, err)
	peak, err = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	require.NoError(t, err)
	b, err = os.ReadFile(c.group + "/memory.events")
	require.NoError(t, err)
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			ended, err = strconv.Atoi(strings.TrimSpace(v))
			require.NoError(t, err)
		}
	}
	return peak, ended
}

// indexRow is what the service `index` did in its container while a collection grew to Items.
type indexRow struct {
	Limit    int   `json:"limit"` // MB
	Items    int   `json:"items"`
	Ended    int   `json:"ended"` // how often the system ended it
	Peak     int64 `json:"peak"`
	Merges   int   `json:"merges"`
	TooLarge int   `json:"too_large"` // merges that it left alone
	Segments int   `json:"segments"`  // at the end, before anything outside the limit worked on it
}

// grow adds items up to this many, with `index` in its container. When the system ends it, what is left to do is done
// without a limit, so that the searches find the same collection.
func (m *measuring) grow(t *testing.T, c *container, items int, space string, shared func()) indexRow {
	t.Helper()
	row := indexRow{Limit: c.mb, Items: items}
	c.fresh(t)
	m.programs = map[string]string{"index": c.program}
	defer func() { m.programs = nil }()
	wake := func(t *testing.T) {
		require.NoError(t, m.store.SAdd(t.Context(), cache.Key(product, "index", "waiting"), space))
	}
	m.running(fmt.Sprintf("%d adding", items), []string{"data", "index"}, func(t *testing.T, logs map[string]*syncBuffer) {
		shared()
		if m.path == "" {
			one, _ := m.send(t, "POST", "collections", fmt.Appendf(nil, `{"path":"a","dimension":%d}`, m.data.dimension))
			m.path = "collections/" + one["id"].(string)
		}
		m.upload(t, items)
		wake(t)
		for {
			waiting, err := m.store.SMembers(t.Context(), cache.Key(product, "index", "waiting"))
			require.NoError(t, err)
			if row.Peak, row.Ended = c.used(t); len(waiting) == 0 || row.Ended > 0 {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		row.Segments = m.segments(t)
		row.Merges = strings.Count(logs["index"].String(), `"muninn.index.merged"`)
		row.TooLarge = strings.Count(logs["index"].String(), `"muninn.index.merge_too_large"`)
	})
	if row.Ended > 0 {
		m.programs = nil
		m.running(fmt.Sprintf("%d merging", items), []string{"index"}, func(t *testing.T, _ map[string]*syncBuffer) {
			wake(t)
			m.settle(t, func() {})
		})
	}
	return row
}

// sample follows the group until the function it gives is called, and gives what was read when the group held the most:
// what it holds by its own count, and what `data` says of itself.
func (c *container) sample(t *testing.T, address string) func() map[string]int64 {
	t.Helper()
	done, out := make(chan struct{}), make(chan map[string]int64)
	number := func(name, key string) (n int64) {
		b, _ := os.ReadFile(c.group + "/" + name)
		for line := range strings.Lines(string(b)) {
			f := strings.Fields(line)
			if key == "" && len(f) == 1 || len(f) == 2 && f[0] == key {
				n, _ = strconv.ParseInt(f[len(f)-1], 10, 64)
			}
		}
		return n
	}
	client := &http.Client{Timeout: time.Second}
	go func() {
		most := map[string]int64{}
		for {
			select {
			case <-done:
				out <- most
				return
			case <-time.After(20 * time.Millisecond):
			}
			now := map[string]int64{"current": number("memory.current", ""), "anon": number("memory.stat", "anon")}
			for _, k := range []string{"file", "shmem", "sock", "kernel", "slab", "slab_reclaimable"} {
				now[k] = number("memory.stat", k)
			}
			// What the kernel cannot take back: neither the pages of files nor what it can drop of its own. A sample
			// above the limit is one of a process that is being ended.
			now["held"] = now["current"] - (now["file"] - now["shmem"]) - now["slab_reclaimable"]
			if now["held"] <= most["held"] || now["current"] > int64(c.mb)<<20 {
				continue
			}
			res, err := client.Get("http://" + address + "/metrics")
			if err != nil {
				continue
			}
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			for line := range strings.Lines(string(b)) {
				if f := strings.Fields(line); len(f) == 2 && strings.HasPrefix(f[0], "muninn_memory_") {
					v, _ := strconv.ParseFloat(f[1], 64)
					now[strings.TrimSuffix(strings.TrimPrefix(f[0], "muninn_memory_"), "_bytes")] = int64(v)
				}
			}
			now["not_go"] = now["anon"] - now["go"]
			most = now
		}
	}()
	return func() map[string]int64 {
		close(done)
		return <-out
	}
}
