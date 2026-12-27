package template

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

// line is a queue whose turns are given one after the other, in the order in which the test looks at them.
type line struct {
	t     *testing.T
	q     *queue
	turns chan string
}

func newLine(t *testing.T) *line {
	l := &line{t, &queue{}, make(chan string)}
	require.NoError(t, l.q.enter(t.Context(), "held", l.q.begin(), time.Hour))
	return l
}

func (l *line) waits() int {
	l.q.mu.Lock()
	defer l.q.mu.Unlock()
	return len(l.q.waiting)
}

// wait puts one more into the queue, and comes back when it stands there. name is what its turn is called.
func (l *line) wait(ctx context.Context, name, of string, age uint64) <-chan error {
	before, out := l.waits(), make(chan error, 1)
	go func() {
		err := l.q.enter(ctx, of, age, time.Hour)
		if err == nil {
			l.turns <- name
		}
		out <- err
	}()
	for l.waits() == before {
		runtime.Gosched()
	}
	return out
}

// order ends the turn that is held and then each of n more, which take what the template of their name takes.
func (l *line) order(n int, took map[string]time.Duration) []string {
	l.q.leave(0)
	var out []string
	for range n {
		name := <-l.turns
		out = append(out, name)
		l.q.leave(took[name])
	}
	return out
}

// Twenty users of a slow template came first. One user of another waits for one table of theirs, not for all.
func TestQueue_ASlowTemplateShutsNobodyOut(t *testing.T) {
	l := newLine(t)
	for range 20 {
		l.wait(t.Context(), "slow", "slow", l.q.begin())
	}
	for range 3 {
		l.wait(t.Context(), "quick", "quick", l.q.begin())
	}
	got := l.order(23, map[string]time.Duration{"slow": 2 * time.Second, "quick": time.Millisecond})
	require.Equal(t, []string{"slow", "quick", "quick", "quick", "slow"}, got[:5])
}

// A template that comes later has its share from then on, and does not make up for the time before.
func TestQueue_ALateTemplateTakesNoMoreThanItsShare(t *testing.T) {
	l := newLine(t)
	took := map[string]time.Duration{"old": time.Second, "new": time.Second}
	for range 12 {
		l.wait(t.Context(), "old", "old", l.q.begin())
	}
	l.q.leave(0)
	for range 5 {
		<-l.turns
		l.q.leave(took["old"])
	}
	// The sixth has its turn now.
	require.Equal(t, "old", <-l.turns)
	for range 6 {
		l.wait(t.Context(), "new", "new", l.q.begin())
	}
	l.q.leave(took["old"])
	var got []string
	for range 6 {
		name := <-l.turns
		got = append(got, name)
		l.q.leave(took[name])
	}
	require.Equal(t, []string{"new", "old", "new", "old", "new", "old"}, got)
}

// Of the users of one template the first to begin has all its tables first: else all of them would end last.
func TestQueue_TheFirstBegunIsFinishedFirst(t *testing.T) {
	l := newLine(t)
	first, second := l.q.begin(), l.q.begin()
	l.wait(t.Context(), "second", "a", second)
	l.wait(t.Context(), "first", "a", first)
	l.wait(t.Context(), "second", "a", second)
	l.wait(t.Context(), "first", "a", first)
	require.Equal(t, []string{"first", "first", "second", "second"}, l.order(4, nil))
}

// Who goes away while waiting takes no turn, also when the turn comes in that moment.
func TestQueue_WhoLeavesTakesNoTurn(t *testing.T) {
	l := newLine(t)
	ctx, stop := context.WithCancel(t.Context())
	gone := l.wait(ctx, "gone", "a", l.q.begin())
	l.wait(t.Context(), "stays", "b", l.q.begin())
	stop()
	require.ErrorIs(t, <-gone, context.Canceled)
	require.Equal(t, []string{"stays"}, l.order(1, nil))

	// Here the turn is there at once and the patience is over at once: which of the two is seen is chance, and over
	// the rounds it is both.
	q, both := &queue{}, map[bool]int{}
	for range 1000 {
		err := q.enter(t.Context(), "a", q.begin(), 0)
		if err == nil {
			q.leave(0)
		}
		both[err == nil]++
		require.False(t, q.taken, "the turn is given back")
		require.Empty(t, q.had, "nothing is kept once nobody waits")
	}
	require.Len(t, both, 2)
	q = &queue{}
	require.NoError(t, q.enter(t.Context(), "a", q.begin(), time.Hour))
	require.True(t, errs.Is(q.enter(t.Context(), "b", q.begin(), time.Nanosecond), "store_unavailable"))
	require.Empty(t, q.waiting)
}
