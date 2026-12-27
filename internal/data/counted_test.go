package data

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// mustNotRead is a body of which no byte may be taken.
type mustNotRead struct{ read bool }

func (m *mustNotRead) Read([]byte) (int, error) { m.read = true; return 0, errors.New("read") }

// count asks the counter of exec, as the middleware does, for a caller and a space, with a body of length bytes.
func (w *world) count(user, space string, length int64) (read bool, err error) {
	w.t.Helper()
	body := &mustNotRead{}
	r := httptest.NewRequest("POST", root+space+"/sql/exec", body)
	r = r.WithContext(credential.With(r.Context(), credential.Caller{Kind: credential.User, User: user}))
	r.ContentLength = length
	r.SetPathValue("space", space)
	_, _, end, err := w.h.counted(false)(httptest.NewRecorder(), r, maxExec)
	if end != nil {
		end()
	}
	return body.read, err
}

func refusal(t *testing.T, err error) string {
	t.Helper()
	var e *errs.Error
	require.ErrorAs(t, err, &e)
	return e.Code
}

// What has no room, or no right, is refused with a key as without one, and before a byte of its body.
func TestCountedBody_RefusedAsWithoutAKey_AndNotRead(t *testing.T) {
	w := newWorld(t)
	w.h.MemoryBytes = func() int64 { return 64 << 20 }
	w.h.bodies.patience = 50 * time.Millisecond
	other := ids.New("usr")
	w.issuer.User(t, other, nil)
	token := w.issuer.Token(t, map[string]any{"sub": other})

	refused := func(user, tokenOf, space, want string) {
		t.Helper()
		// Neither body ever ends: an answer at all says that nobody waited for it.
		for _, headers := range [][]string{nil, {"Idempotency-Key", ids.New("req")}} {
			end, answered, said := w.sentWith(tokenOf, 1<<20, headers...)
			select {
			case <-answered:
			case <-time.After(5 * time.Second):
				t.Fatalf("no answer before the body, with %v", headers)
			}
			end()
			require.Equal(t, want, said.said(t), "%v", headers)
		}
		read, err := w.count(user, space, 1<<20)
		require.False(t, read)
		require.Equal(t, strings.Fields(want)[0], refusal(t, err))
	}

	// Another caller holds all that bodies may take.
	hold, _ := w.sent(token, maxExec)
	w.bodies(maxExec, 0)
	refused(w.user, w.token, "me", "store_unavailable busy")
	w.bodies(maxExec, 0)
	hold()
	w.bodies(0, 0)

	// The caller has as many statements as one may have.
	var held []func()
	for range atOnce {
		end, _ := w.sent(w.token, 1<<10)
		held = append(held, end)
	}
	w.bodies(atOnce<<10, 0)
	refused(w.user, w.token, "me", "rate_limited")
	for _, end := range held {
		end()
	}
	w.bodies(0, 0)

	// A space that is not the caller's to write.
	read, err := w.count(w.user, ids.New("spc"), 1<<20)
	require.False(t, read)
	require.Equal(t, "space_not_found", refusal(t, err))
	require.Zero(t, w.h.room.used())
}

// The body is counted once, and stays counted until the middleware ends it, though the handler has ended.
func TestCountedBody_HeldUntilTheEnd(t *testing.T) {
	w := newWorld(t)
	r := httptest.NewRequest("POST", root+"me/sql/exec", strings.NewReader("{}"))
	r = r.WithContext(credential.With(context.Background(), credential.Caller{Kind: credential.User, User: w.user}))
	r.SetPathValue("space", "me")
	b, next, end, err := w.h.counted(false)(httptest.NewRecorder(), r, maxExec)
	require.NoError(t, err)
	require.Equal(t, "{}", string(b))
	require.EqualValues(t, 2, w.h.bodies.used())
	_, _, p, again, err := w.h.writing(nil, next)
	require.NoError(t, err)
	require.Equal(t, b, again)
	p.end()
	require.EqualValues(t, 2, w.h.bodies.used())
	end()
	require.Zero(t, w.h.bodies.used())
	require.Empty(t, w.h.room.callers)
	require.Empty(t, w.h.bodies.callers)
}

// One large body with a key is counted once: twice would be more than there is, and it would wait for itself.
func TestCountedBody_DoesNotWaitForItself(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a)")
	w.h.MemoryBytes = func() int64 { return 64 << 20 }
	w.h.bodies.patience = time.Second
	body := `{"file":"` + id + `","base":1,"statements":[{"sql":"INSERT INTO t VALUES (1)"}]}` + strings.Repeat(" ", 6<<20)
	first := w.do(w.token, "POST", "me/sql/exec", body, "Idempotency-Key", "large")
	require.Equal(t, http.StatusOK, first.status, "%s", first.body)
	w.bodies(0, 0)
	again := w.do(w.token, "POST", "me/sql/exec", body, "Idempotency-Key", "large")
	require.Equal(t, string(first.body), string(again.body), "a replay")
	w.bodies(0, 0)
	require.Equal(t, "idempotency_conflict", w.do(w.token, "POST", "me/sql/exec", body+" ", "Idempotency-Key", "large").said(t))
	w.bodies(0, 0)
	require.Equal(t, "invalid_request", w.do(w.token, "POST", "me/sql/exec", strings.Repeat(" ", maxExec+1), "Idempotency-Key", "long").said(t))
	w.bodies(0, 0)
	require.Zero(t, w.h.room.used())
	require.Empty(t, w.h.room.callers)
	require.Equal(t, `[[1]]`, w.rows(id, "SELECT a FROM t"), "written once")
}

// The routes that delete take their key the same way, and give everything back.
func TestCountedBody_DeletingRoutes(t *testing.T) {
	w := newWorld(t)
	id := w.collection("c", 1, "cosine")
	item := w.remember(map[string]any{"text": "a"})["id"].(string)
	for _, c := range [][3]string{{"DELETE", "me/memory/" + item, ""}, {"DELETE", collections + "/" + id, ""}} {
		first := w.do(w.token, c[0], c[1], c[2], "Idempotency-Key", "k"+c[1])
		require.Less(t, first.status, 300, "%s", first.body)
		require.Equal(t, first, w.do(w.token, c[0], c[1], c[2], "Idempotency-Key", "k"+c[1]))
		w.bodies(0, 0)
		require.Empty(t, w.h.room.callers)
		require.Empty(t, w.h.bodies.callers)
	}
}

// A request that has no body takes no memory for one: it does not stand in the line of those who wait for it.
func TestCountedBody_NoBodyDoesNotWait(t *testing.T) {
	w := newWorld(t)
	id := w.collection("c", 1, "cosine")
	other := w.collection("d", 1, "cosine")
	item := w.remember(map[string]any{"text": "a"})["id"].(string)
	w.h.MemoryBytes = func() int64 { return 64 << 20 }
	w.h.bodies.patience = time.Hour
	token := func() string {
		user := ids.New("usr")
		w.issuer.User(t, user, nil)
		return w.issuer.Token(t, map[string]any{"sub": user})
	}
	// One caller holds all that bodies may take, and another waits for its place.
	first, _ := w.sent(token(), maxExec)
	defer first()
	w.bodies(maxExec, 0)
	second, _ := w.sent(token(), 1<<20)
	defer second()
	w.bodies(maxExec, 1)

	for _, c := range []struct {
		path    string
		headers []string
	}{
		{"me/memory/" + item, []string{"Idempotency-Key", "item"}},
		{collections + "/" + id, []string{"Idempotency-Key", "collection"}},
		{collections + "/" + other, nil},
	} {
		done := make(chan answer, 1)
		go func() { done <- w.do(w.token, "DELETE", c.path, "", c.headers...) }()
		select {
		case got := <-done:
			require.Less(t, got.status, 300, "%s: %s", c.path, got.body)
		case <-time.After(5 * time.Second):
			t.Fatalf("a delete without a body waits for body memory: %s %v", c.path, c.headers)
		}
		w.bodies(maxExec, 1)
	}
}
