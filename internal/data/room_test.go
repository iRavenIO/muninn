package data

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// now asks for memory, and says whether it was there at once. A request that had to wait is taken back.
func now(t *testing.T, r *room, caller string, size, total int64) (*place, bool) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	before := r.waits()
	type result struct {
		p   *place
		err error
	}
	done := make(chan result, 1)
	go func() {
		p, err := take(r, ctx, caller, size, func() int64 { return total })
		done <- result{p, err}
	}()
	for {
		select {
		case got := <-done:
			require.NoError(t, got.err)
			return got.p, true
		default:
		}
		if r.waits() > before { // it was looked at in the same moment, and there is no room
			stop()
			require.Error(t, (<-done).err)
			return nil, false
		}
		time.Sleep(time.Microsecond)
	}
}

// Two callers who ask for all they can get leave a third what the third needs.
func TestRoom_ThirdCaller(t *testing.T) {
	const total = 1024
	r := &room{patience: time.Hour}
	for _, size := range []int64{246, 246, 100, 65} {
		for _, caller := range []string{"a", "b"} {
			now(t, r, caller, size, total)
		}
	}
	require.LessOrEqual(t, r.used(), int64(total/2+246))
	_, ok := now(t, r, "c", 65, total)
	require.True(t, ok, "%d of %d are held by two", r.used(), total)
	_, ok = now(t, r, "c", 65, total)
	require.False(t, ok, "who holds something waits while others may come")
}

// Each of many greedy callers has one statement before any has more than the half that all share.
func TestRoom_ManyCallers(t *testing.T) {
	const total, size = 1000, 100
	r := &room{patience: time.Hour}
	var had []string
	for i := range 7 {
		caller := fmt.Sprint(i)
		for n := range atOnce {
			if _, ok := now(t, r, caller, size, total); ok && n == 0 {
				had = append(had, caller)
			}
		}
	}
	require.Len(t, had, 7, "%d held", r.used())
}

// Whatever comes and goes: what is held is at most half and one statement for each caller.
func TestRoom_AnyOrder(t *testing.T) {
	const total, largest = 1000, 120
	for seed := range uint64(20) {
		r := &room{patience: time.Hour}
		rnd := rand.New(rand.NewPCG(seed, 12))
		held := map[string][]*place{}
		for range 500 {
			caller := fmt.Sprint(rnd.IntN(12))
			mine := held[caller]
			if len(mine) > 0 && (len(mine) == atOnce || rnd.IntN(3) == 0) {
				i := rnd.IntN(len(mine))
				mine[i].end()
				held[caller] = append(mine[:i:i], mine[i+1:]...)
				continue
			}
			before := r.used()
			size := 1 + rnd.Int64N(largest)
			p, ok := now(t, r, caller, size, total)
			if len(mine) == 0 {
				require.Equal(t, before+size <= total, ok, "seed %d: a caller with nothing, %d held, %d asked", seed, before, size)
			}
			if ok {
				held[caller] = append(mine, p)
			}
			with := int64(0)
			for _, l := range held {
				with += int64(min(len(l), 1))
			}
			require.LessOrEqual(t, r.used(), total/2+largest*with, "seed %d", seed)
		}
		for _, l := range held {
			for _, p := range l {
				p.end()
			}
		}
		require.Zero(t, r.used())
	}
}

// sent begins a change whose body does not end. length is -1 for one that does not say how long it is. answered is
// closed when the service has answered or broken off.
func (w *world) sent(token string, length int64) (end func(), answered chan struct{}) {
	w.t.Helper()
	end, answered, _ = w.sentWith(token, length)
	return end, answered
}

// sentWith is sent with headers; said gives the answer, once answered is closed.
func (w *world) sentWith(token string, length int64, headers ...string) (end func(), answered chan struct{}, said *answer) {
	w.t.Helper()
	from, to := io.Pipe()
	ctx, stop := context.WithCancel(w.t.Context())
	req, err := http.NewRequestWithContext(ctx, "POST", w.base+root+"me/sql/exec", from)
	require.NoError(w.t, err)
	req.ContentLength = length
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	done := make(chan struct{})
	got := &answer{}
	go func() {
		defer close(done)
		if res, err := http.DefaultClient.Do(req); err == nil {
			b, _ := io.ReadAll(res.Body)
			*got = answer{res.StatusCode, b}
			_ = res.Body.Close()
		}
	}()
	go func() { _, _ = to.Write([]byte(`{"file":`)) }()
	return func() { stop(); _ = to.CloseWithError(io.ErrUnexpectedEOF); <-done }, done, got
}

func (w *world) bodies(want int64, waits int) {
	w.t.Helper()
	require.Eventually(w.t, func() bool { return w.h.bodies.used() == want && w.h.bodies.waits() == waits }, time.Minute, time.Millisecond,
		"%d bytes of bodies are counted, not %d", w.h.bodies.used(), want)
}

// A body counts before it is there, and no more once its request has ended, however it ended.
func TestBody_CountedBeforeItIsRead(t *testing.T) {
	w := newWorld(t)
	first, _ := w.sent(w.token, 5<<20)
	second, _ := w.sent(w.token, -1)
	w.bodies(5<<20+maxExec, 0)
	require.Zero(t, w.h.room.used())
	first()
	w.bodies(maxExec, 0)

	// An eighth of 64 MB is one such body: another caller's waits for its place.
	w.h.MemoryBytes = func() int64 { return 64 << 20 }
	other := ids.New("usr")
	w.issuer.User(t, other, nil)
	third, _ := w.sent(w.issuer.Token(t, map[string]any{"sub": other}), 1<<20)
	w.bodies(maxExec, 1)
	second()
	w.bodies(1<<20, 0)
	third()
	w.bodies(0, 0)
	w.h.MemoryBytes = func() int64 { return 1 << 30 }

	id := w.create("a.db", "CREATE TABLE t(a)")
	for _, c := range [][3]string{{"exec", "nonsense", "invalid_request"}, {"exec", `{"file":"` + id + `"}`, "invalid_request"}, {"query", `{"file":"none.db","sql":"SELECT 1"}`, "file_not_found"},
		{"exec", `{"file":"` + id + `","base":7}`, "version_conflict"}, {"query", `{"file":"` + id + `","sql":"SELECT x"}`, "sql_refused wrong"},
		{"create", `{"path":"a.db"}`, "version_conflict"}, {"query", strings.Repeat(" ", maxQuery+1), "invalid_request"}} {
		require.Equal(t, c[2], w.do(w.token, "POST", "me/sql/"+c[0], c[1]).said(t), "%.60s", c[1])
		w.bodies(0, 0)
	}
	require.Equal(t, `[[1]]`, w.rows(id, "SELECT 1"))
	w.bodies(0, 0)
	require.Equal(t, 200, w.exec(id, 1, "INSERT INTO t VALUES (1)").status)
	w.bodies(0, 0)
	require.Zero(t, w.h.room.used())
}

// A body that does not come gives its place back.
func TestBody_ThatDoesNotCome(t *testing.T) {
	w := newWorld(t)
	w.h.slow = 50 * time.Millisecond
	end, done := w.sent(w.token, 1<<20)
	defer end()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("a body that does not come is still waited for")
	}
	w.bodies(0, 0)
}
