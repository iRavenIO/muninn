package data

import (
	"context"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// allocated is how many bytes f asks of the heap, also those it gives back.
func allocated(f func()) int64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc - before.TotalAlloc)
}

// A body of a few megabytes says millions of values. It costs its bytes, and not what they would become.
func TestBody_CostsItsBytes(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a)")
	zeros := strings.Repeat("0,", 4_000_000-200) + "0"
	many := `[` + strings.TrimSuffix(strings.Repeat(`{},`, 2_600_000), ",") + `]`
	names := strings.Builder{}
	for i := range 600_000 {
		names.WriteString(`"` + strconv.Itoa(i) + `":0,`)
	}
	for name, c := range map[string]struct {
		space, body, want string
		most              int64
	}{
		"no access":       {ids.New("spc"), `{"file":"` + id + `","base":1,"statements":[{"sql":"SELECT 1","params":[` + zeros + `]}]}`, "space_not_found", 16 << 20},
		"many values":     {"me", `{"file":"` + id + `","base":1,"statements":[{"sql":"SELECT 1","params":[` + zeros + `]}]}`, "invalid_request", 48 << 20},
		"many statements": {"me", `{"file":"` + id + `","base":1,"statements":` + many + `}`, "invalid_request", 48 << 20},
		"many names":      {"me", `{"file":"` + id + `","base":1,"statements":[{"sql":"SELECT 1","params":[{` + names.String() + `"$blob":""}]}]}`, "invalid_request", 48 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			var got answer
			took := allocated(func() { got = w.do(w.token, "POST", c.space+"/sql/exec", c.body) })
			t.Logf("%d MB for %d MB", took>>20, len(c.body)>>20)
			require.Equal(t, c.want, got.said(t))
			require.Less(t, took, c.most)
			require.Zero(t, w.h.room.used())
		})
	}
}

// One user is one caller, with however many keys; and the users behind one key are each one.
func TestCaller_IsTheUser(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a)")
	body := `{"file":"` + id + `","sql":"SELECT 1"}`
	in, out := make(chan bool, 100), make(chan bool)
	w.h.opened = func() { in <- true; <-out }
	var all sync.WaitGroup
	for range atOnce {
		key := w.issuer.KeyWith(t, map[string]any{"user": w.user}, "muninn.user")
		all.Go(func() {
			if got := w.do(key, "POST", "me/sql/query", body); got.status != 200 {
				t.Errorf("%s", got.body)
			}
		})
	}
	arrived := func(n int) {
		t.Helper()
		for range n {
			select {
			case <-in:
			case <-time.After(time.Minute):
				t.Fatal("a statement did not begin")
			}
		}
	}
	arrived(atOnce)
	done := make(chan answer, 1)
	another := w.issuer.KeyWith(t, map[string]any{"user": w.user}, "muninn.user")
	go func() { done <- w.do(another, "POST", "me/sql/query", body) }()
	select {
	case got := <-done:
		require.Equal(t, 429, got.status, "%s", got.body)
	case <-in:
		t.Error("a fifth key of one user began a fifth statement")
	}
	close(out)
	all.Wait()
}

// What one caller holds leaves room for others.
func TestRoom_Share(t *testing.T) {
	r := &room{patience: time.Hour}
	total := func() int64 { return 100 }
	ctx := t.Context()
	a, err := take(r, ctx, "a", 40, total)
	require.NoError(t, err)
	second := make(chan *place, 1)
	go func() {
		p, _ := take(r, ctx, "a", 20, total)
		second <- p
	}()
	require.Eventually(t, func() bool { return r.waits() == 1 }, time.Minute, time.Millisecond, "one caller took more than half")
	// The one that waits for its own caller keeps nobody else waiting.
	b, err := take(r, ctx, "b", 50, total)
	require.NoError(t, err)
	b.end()
	require.Equal(t, 1, r.waits())
	a.end()
	(<-second).end()
	require.Zero(t, r.used())

	// One statement may need more than half: when its caller has nothing else.
	big, err := take(r, ctx, "a", 60, total)
	require.NoError(t, err)
	b, err = take(r, ctx, "b", 40, total)
	require.NoError(t, err)
	b.end()
	big.end()
}

func take(r *room, ctx context.Context, caller string, size int64, total func() int64) (*place, error) {
	p, err := r.enter(caller)
	if err != nil {
		return nil, err
	}
	if err := p.take(ctx, size, total, nil); err != nil {
		p.end()
		return nil, err
	}
	return p, nil
}

// What bodyNeed says holds for the bodies that become the most.
func TestBody_Need(t *testing.T) {
	full := func(value string, of int) string {
		one := `{"sql":"","params":[` + strings.TrimSuffix(strings.Repeat(value+",", of), ",") + `]}`
		return `{"statements":[` + strings.TrimSuffix(strings.Repeat(one+",", sqlbox.MaxStatements), ",") + `]}`
	}
	for name, b := range map[string]string{
		"numbers": full("1000", sqlbox.MaxParams), "texts": full(`"a"`, sqlbox.MaxParams), "long texts": full(`"`+strings.Repeat("a", 70)+`"`, sqlbox.MaxParams),
		"blobs": full(`{"$blob":"AAAA"}`, sqlbox.MaxParams), "one text": full(`"`+strings.Repeat("a", 75_000)+`"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			var list []sqlbox.Stmt
			kept := held(func() any {
				require.NoError(t, decode([]byte(b), map[string]field{"statements": statements(&list)}))
				return list
			})
			t.Logf("%d KB held for %d KB, %d KB counted", kept>>10, len(b)>>10, bodyNeed(len(b), sqlbox.MaxStatements)>>10)
			require.Len(t, list, sqlbox.MaxStatements)
			require.Less(t, kept, bodyNeed(len(b), sqlbox.MaxStatements))
		})
	}
}

func held(f func() any) int64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	v := f()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(v)
	return int64(after.HeapAlloc) - int64(before.HeapAlloc)
}

func TestBody_Refused(t *testing.T) {
	var list []sqlbox.Stmt
	var file string
	var base int
	for body, want := range map[string]string{
		``: "", `[]`: "", `{"file":"a"} {}`: "", `{"file":"a"`: "", "{\"file\":\"\xff\"}": "", `{"statements":[{"sql":"a","params":[1`: "",
		`{"file":1}`: "file", `{"file":"a","file":"b"}`: "file", `{"File":"a"}`: "File", `{"base":"1"}`: "base", `{"base":1.5}`: "base",
		`{"base":99999999999999999999}`: "base", `{"statements":{}}`: "statements", `{"statements":[1]}`: "statements", `{"statements":[null]}`: "statements",
		`{"statements":[{"sql":1}]}`: "sql", `{"statements":[{"other":1}]}`: "other", `{"statements":[{"params":1}]}`: "params",
		`{"statements":[{"params":[true]}]}`: "params", `{"statements":[{"params":[[]]}]}`: "params", `{"statements":[{"params":[{}]}]}`: "params",
		`{"statements":[{"params":[{"$blob":"?"}]}]}`: "params", `{"statements":[{"params":[{"$blob":"","a":1}]}]}`: "params",
		`{"statements":[{"params":[1e999]}]}`: "params",
	} {
		err := decode([]byte(body), map[string]field{"file": text(&file), "base": number(&base), "statements": statements(&list)})
		var e *errs.Error
		require.ErrorAs(t, err, &e, "%s", body)
		require.Equal(t, "invalid_request", e.Code, "%s", body)
		got, _ := e.Details["field"].(string)
		require.Equal(t, want, got, "%s", body)
	}
	list = nil
	require.NoError(t, decode([]byte(` {"base":3,"file":null,"statements":[{"sql":"a\u0041","params":[null,1,-2.5,"x",{"$blob":"AAE="},9223372036854775808]},{"params":null}]} `),
		map[string]field{"file": text(&file), "base": number(&base), "statements": statements(&list)}))
	require.Equal(t, 3, base)
	require.Equal(t, []sqlbox.Stmt{{SQL: "aA", Params: []any{nil, int64(1), -2.5, "x", []byte{0, 1}, 9223372036854775808.0}}, {}}, list)
}
