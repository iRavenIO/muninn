package space

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

var both = map[string]bool{"conditional": true, "lock": false}

func bothKinds(t *testing.T, f func(t *testing.T, w *world)) {
	t.Helper()
	for name, conditional := range both {
		t.Run(name, func(t *testing.T) { f(t, newWorld(t, conditional)) })
	}
}

func refusal(t *testing.T, err error) *errs.Error {
	t.Helper()
	var e *errs.Error
	require.ErrorAs(t, err, &e)
	return e
}

func TestCommit_AndItsEffects(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp := w.space()
		n, r, err := sp.Commit(t.Context(), "user", []Change{create("notes/a.md", "one"), create("b", "")})
		require.NoError(t, err)
		require.Equal(t, uint64(1), n)
		st := state(t, sp)
		require.Equal(t, []domain.Result{{File: r[0].File, Version: 1}, {File: r[1].File, Version: 1}}, r)
		f := st.Files[r[0].File]
		require.Equal(t, "one", content(t, sp, f.Versions[0].Object))
		require.Equal(t, sum("one"), f.Versions[0].SHA256)
		require.Equal(t, int64(3), st.Bytes)
		v, _, err := w.cache.Get(t.Context(), "muninn:head:"+w.id.Owner())
		require.NoError(t, err)
		require.Equal(t, "1", v)
		v, _, err = w.cache.Get(t.Context(), "muninn:size:"+w.id.Owner())
		require.NoError(t, err)
		require.Regexp(t, `^\{"files":\d+,"bytes":3,"changed_at":"[^"]+"\}$`, v)
		sent := w.queue.Sent("odin.muninn.space.changed")
		require.Len(t, sent, 1)
		require.JSONEq(t, `{"space":"`+w.id.Owner()+`","commit":1}`, string(sent[0].Data))

		must(t, sp, on(domain.OpDelete, r[1].File, 1))
		must(t, sp, on(domain.OpRestore, r[1].File, 1))
		moved := on(domain.OpMove, r[1].File, 1)
		moved.Path = "c"
		must(t, sp, moved)
		old := on(domain.OpRestore, r[1].File, 1)
		old.Version = 1
		require.Equal(t, 2, must(t, sp, old)[0].Version)
		drop := on(domain.OpDrop, r[1].File, 0)
		drop.Versions = []int{1}
		must(t, sp, drop, Change{Op: domain.OpTemplate, TemplateID: ids.New("tpl"), Version: 1})
		require.Equal(t, 0, must(t, sp, on(domain.OpPurge, r[1].File, 2))[0].Version)
		require.Equal(t, 1, state(t, w.space()).Template.Version)
		require.Equal(t, state(t, sp), state(t, w.space()))
	})
}

func TestCommit_CacheAndQueueAway_TheWriteStands(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	w.cache.SetDown(true)
	w.queue.SetDown(true)
	must(t, sp, create("a", "x"))
	require.Equal(t, uint64(1), state(t, w.space()).Head)
}

func TestCommit_Refusals_WriteNothing(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp := w.space()
		r := must(t, sp, create("notes/a.md", "one"), create("b", "two"), create("t", "x"))
		must(t, sp, on(domain.OpDelete, r[2].File, 1))
		before := w.mem.under("")
		try := func(code string, changes ...Change) *errs.Error {
			t.Helper()
			_, _, err := sp.Commit(t.Context(), "user", changes)
			e := refusal(t, err)
			require.Equal(t, code, e.Code)
			require.Equal(t, before, w.mem.under(""))
			return e
		}
		a := r[0].File
		require.Equal(t, map[string]any{"file": a, "version": 1}, try("version_conflict", update(a, 0, "x")).Details)
		require.Equal(t, map[string]any{"file": a, "version": 1}, try("version_conflict", create("notes/a.md", "x")).Details)
		try("version_conflict", update(r[2].File, 1, "into the trash"))
		try("version_conflict", on(domain.OpDelete, a, 7))
		require.Equal(t, "case_clash", try("path_invalid", create("Notes/A.md", "x")).Details["reason"])
		to := on(domain.OpMove, a, 1)
		to.Path = "b"
		require.Equal(t, "taken", try("path_invalid", to).Details["reason"])
		require.Equal(t, "reserved", try("path_invalid", create(".muninn/x", "x")).Details["reason"])
		require.Equal(t, "taken", try("path_invalid", create("new", "1"), func() Change {
			c := on(domain.OpMove, a, 1)
			c.Path = "new"
			return c
		}()).Details["reason"])
		try("file_not_found", update(ids.New("fil"), 1, "x"))
		try("invalid_request")
		try("invalid_request", update(a, 1, "x"), on(domain.OpDelete, a, 1))
		try("invalid_request", on(domain.OpRestore, a, 1))
		longer := create("l", "short")
		longer.Body = strings.NewReader("much longer than said")
		try("invalid_request", longer)
		_, _, err := sp.Commit(t.Context(), "somebody", []Change{create("x", "x")})
		require.Equal(t, "invalid_request", refusal(t, err).Code)
		// All or nothing: the good change goes with the bad one.
		try("version_conflict", create("good", "x"), update(a, 9, "x"))
	})
}

func TestCommit_Max100Changes(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	many := func(n int) []Change {
		var out []Change
		for i := range n {
			out = append(out, create(ids.New("x")+string(rune('a'+i%26)), "x"))
		}
		return out
	}
	_, _, err := sp.Commit(t.Context(), "user", many(101))
	require.Equal(t, "invalid_request", refusal(t, err).Code)
	require.Empty(t, w.mem.under(w.key("v/")), "nothing is uploaded for a commit that cannot be")
	_, r, err := sp.Commit(t.Context(), "user", many(100))
	require.NoError(t, err)
	require.Len(t, r, 100)
}

func TestCommit_Limits(t *testing.T) {
	w := newWorld(t, true)
	w.limits = Limits{SpaceBytes: 10, FileBytes: 8}
	sp := w.space()
	try := func(code string, c Change) {
		t.Helper()
		_, _, err := sp.Commit(t.Context(), "user", []Change{c})
		require.Equal(t, code, refusal(t, err).Code)
	}
	try("file_too_large", create("a", "123456789"))
	unsaid := create("a", "123456789")
	unsaid.Size = 0
	try("file_too_large", unsaid)
	r := must(t, sp, create("a", "12345678"))
	try("space_full", create("b", "123"))
	unsaid = create("b", "123")
	unsaid.Size = 0
	try("space_full", unsaid)
	require.Len(t, w.mem.under(w.key("v/")), 1)
	// A full space can still be emptied.
	w.limits.SpaceBytes = 1
	must(t, sp, on(domain.OpDelete, r[0].File, 1))
	must(t, sp, on(domain.OpPurge, r[0].File, 1))
}

func TestCommit_BodyOfUnknownSize(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	for _, n := range []int{0, 1, bufferBody + 3} {
		big := strings.Repeat("y", n)
		c := create(ids.New("x"), big)
		c.Size = 0
		r := must(t, sp, c)
		require.Equal(t, big, content(t, sp, state(t, sp).Files[r[0].File].Versions[0].Object))
	}
}

func TestCommit_TwoWritersFromOneBase(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		a, b := w.space(), w.space()
		r := must(t, a, create("x", "0"), create("y", "0"))
		state(t, b)
		x, y := r[0].File, r[1].File
		must(t, a, update(x, 1, "a"))
		// b still holds the state from before. Another file is no conflict, the same file is.
		must(t, b, update(y, 1, "b"))
		_, _, err := b.Commit(t.Context(), "user", []Change{update(x, 1, "b")})
		require.Equal(t, map[string]any{"file": x, "version": 2}, refusal(t, err).Details)
	})
}

// between runs f once, after the first upload of the next commit of a writer and before its log is written.
func between(w *world, f func()) {
	var once sync.Once
	w.mem.after = func(op, key string) {
		if op == "put" && strings.Contains(key, "/v/") {
			once.Do(func() {
				w.mem.after = nil
				f()
			})
		}
	}
}

func TestLoser_RemovesOnlyItsOwnObject(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		a, b := w.space(), w.space()
		r := must(t, a, create("x", "0"))
		x := r[0].File
		var kept []string
		between(w, func() {
			must(t, b, update(x, 1, "winner"))
			kept = w.mem.under(w.key("v/"))
		})
		_, _, err := a.Commit(t.Context(), "user", []Change{update(x, 1, "loser")})
		require.Equal(t, "version_conflict", refusal(t, err).Code)
		// kept holds the loser's object too, which was there when the winner had written.
		require.Len(t, kept, 3)
		require.Len(t, w.mem.under(w.key("v/")), 2)
		whole(t, a, state(t, a))
		require.Equal(t, uint64(2), state(t, a).Head)
	})
}

// A change that leaves the version as it is still touches the file: a writer that raced it has to look again.
func TestCommit_LoserAfterAMoveOfTheSameFile_Conflicts(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		a, b := w.space(), w.space()
		x := must(t, a, create("x", "0"))[0].File
		between(w, func() {
			c := on(domain.OpMove, x, 1)
			c.Path = "z"
			must(t, b, c)
		})
		_, _, err := a.Commit(t.Context(), "user", []Change{update(x, 1, "new")})
		require.Equal(t, "version_conflict", refusal(t, err).Code)
		require.Equal(t, 1, must(t, a, on(domain.OpDelete, x, 1))[0].Version)
		// A removal decided from an older state says what it saw.
		must(t, b, on(domain.OpRestore, x, 1))
		late := on(domain.OpPurge, x, 1)
		late.Seen = 3
		_, _, err = a.Commit(t.Context(), "muninn", []Change{late})
		require.Equal(t, "version_conflict", refusal(t, err).Code)
	})
}

func TestLostAnswer_IsOneCommit(t *testing.T) {
	for name, f := range map[string]fault{"lost": lost, "broken": broken, "late": late} {
		t.Run(name, func(t *testing.T) {
			bothKinds(t, func(t *testing.T, w *world) {
				if !w.conditional && f == late {
					return // A write under the lock cannot be held back once it arrives late, so there is no such case.
				}
				sp := w.space()
				n := 0
				w.mem.meet = func(op, key string) fault {
					if (op == "create" || op == "put") && strings.Contains(key, "/log/") {
						if n++; n == 1 {
							return f
						}
					}
					return fine
				}
				c, _, err := sp.Commit(t.Context(), "user", []Change{create("x", "body")}, Idempotent("k"))
				if !w.conditional && f == broken {
					require.Equal(t, "store_unavailable", refusal(t, err).Code)
					c, _, err = sp.Commit(t.Context(), "user", []Change{create("x", "body")}, Idempotent("k"))
				}
				require.NoError(t, err)
				require.Equal(t, uint64(1), c)
				w.mem.settle()
				st := state(t, w.space())
				require.Equal(t, uint64(1), st.Head)
				whole(t, sp, st)
			})
		})
	}
}

func TestAnswerNeverComes_NothingItNamesIsRemoved(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp := w.space()
		// The write lands, and every look at it fails.
		wrote := false
		w.mem.meet = func(op, key string) fault {
			log := strings.Contains(key, "/log/")
			switch {
			case (op == "create" || op == "put") && log && !wrote:
				wrote = true
				return lost
			case op == "get" && log && wrote:
				return broken
			}
			return fine
		}
		_, _, err := sp.Commit(t.Context(), "user", []Change{create("x", "body")}, Idempotent("k"))
		require.Equal(t, "store_unavailable", refusal(t, err).Code)
		require.Len(t, w.mem.under(w.key("v/")), 1)
		w.mem.settle()
		c, _, err := sp.Commit(t.Context(), "user", []Change{create("x", "body")}, Idempotent("k"))
		require.NoError(t, err)
		require.Equal(t, uint64(1), c)
		whole(t, sp, state(t, sp))
		require.Len(t, w.mem.under(w.key("v/")), 1)
	})
}

func TestIdempotencyKey_SameCommit(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		a := w.space()
		send := func(sp *Space, author, body string) (uint64, []domain.Result, error) {
			return sp.Commit(t.Context(), author, []Change{create("x", body)}, Idempotent("key-1"))
		}
		n, r, err := send(a, "user", "body")
		require.NoError(t, err)
		must(t, a, create("other", "1"))
		// The same copy, and another one that starts from nothing with an empty cache.
		require.NoError(t, w.cache.Del(t.Context(), "muninn:head:"+w.id.Owner()))
		for _, sp := range []*Space{a, w.space()} {
			n2, r2, err := send(sp, "user", "body")
			require.NoError(t, err)
			require.Equal(t, n, n2)
			require.Equal(t, r, r2)
			_, _, err = send(sp, "user", "another body")
			require.Equal(t, "idempotency_conflict", refusal(t, err).Code)
		}
		require.Len(t, w.mem.under(w.key("v/")), 2)
		// And from a snapshot, without the commits before it.
		_, err = a.WriteSnapshot(t.Context())
		require.NoError(t, err)
		require.NoError(t, w.mem.Delete(t.Context(), w.key(LogName(1))))
		n2, r2, err := send(w.space(), "user", "body")
		require.NoError(t, err)
		require.Equal(t, n, n2)
		require.Equal(t, r, r2)
		// The key is the caller's own.
		_, _, err = send(a, "key:"+ids.New("key"), "body")
		require.Equal(t, "version_conflict", refusal(t, err).Code)
	})
}

func TestIdempotencyKey_TwoCopiesAtOnce(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		a, b := w.space(), w.space()
		var first uint64
		between(w, func() {
			var err error
			first, _, err = b.Commit(t.Context(), "user", []Change{create("x", "body")}, Idempotent("k"))
			require.NoError(t, err)
		})
		second, _, err := a.Commit(t.Context(), "user", []Change{create("x", "body")}, Idempotent("k"))
		require.NoError(t, err)
		require.Equal(t, first, second)
		require.Equal(t, uint64(1), state(t, a).Head)
		require.Len(t, w.mem.under(w.key("v/")), 1)
	})
}

// history makes a space with commits of every kind and takes a snapshot in the middle.
func history(t *testing.T, w *world, snapshot bool) *Space {
	t.Helper()
	sp := w.space()
	r := must(t, sp, create("notes/a.md", "one"), create("b", "two"))
	_, _, err := sp.Commit(t.Context(), "user", []Change{update(r[0].File, 1, "three")}, Idempotent("k"))
	require.NoError(t, err)
	must(t, sp, on(domain.OpDelete, r[1].File, 1))
	if snapshot {
		n, err := sp.WriteSnapshot(t.Context())
		require.NoError(t, err)
		require.Equal(t, uint64(3), n)
	}
	drop := on(domain.OpDrop, r[0].File, 0)
	drop.Versions = []int{1}
	must(t, sp, drop, Change{Op: domain.OpTemplate, TemplateID: ids.New("tpl"), Version: 1})
	must(t, sp, on(domain.OpRestore, r[1].File, 1))
	return sp
}

func TestApply_SameLogSameState(t *testing.T) {
	w := newWorld(t, true)
	// One copy follows commit by commit, another reads it all at the end, a third starts from a snapshot.
	follower := w.space()
	state(t, follower)
	writer := w.space()
	var last string
	for i := range 6 {
		c := create(ids.New("x"), "a")
		if i%2 == 1 {
			c = update(last, 1, "b")
		}
		last = must(t, writer, c)[0].File
		if i == 3 {
			_, err := writer.WriteSnapshot(t.Context())
			require.NoError(t, err)
		}
		state(t, follower)
	}
	fromSnapshot := state(t, w.space())
	require.NoError(t, w.mem.Delete(t.Context(), w.key(SnapName(4))))
	fromNothing := state(t, w.space())
	require.Equal(t, fromNothing, state(t, follower))
	require.Equal(t, fromNothing, fromSnapshot)
}

func TestSnapshot_LoadEqualsReplay(t *testing.T) {
	w := newWorld(t, true)
	sp := history(t, w, true)
	replay := state(t, sp)
	_, err := sp.WriteSnapshot(t.Context())
	require.NoError(t, err)
	gets := len(w.mem.gets)
	require.Equal(t, replay, state(t, w.space()))
	// The newest snapshot, and no commit and no older snapshot.
	require.Equal(t, []string{w.key(SnapName(5))}, w.mem.gets[gets:])
}

func (w *world) plant(t *testing.T, name string, plain []byte) {
	t.Helper()
	key, err := w.holder().Open(t.Context(), w.id.Prefix(), w.header.KeySealed)
	require.NoError(t, err)
	b, err := io.ReadAll(seal.Encrypt(key, w.id.Object(name), bytes.NewReader(plain)))
	require.NoError(t, err)
	w.mem.mu.Lock()
	defer w.mem.mu.Unlock()
	w.mem.set(w.key(name), b)
}

func zipped(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := gzipWriter(&b)
	_, err := z.Write([]byte(s))
	require.NoError(t, err)
	require.NoError(t, z.Close())
	return b.Bytes()
}

func TestSnapshot_ThatDoesNotRead_IsPassedOver(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, w *world){
		"missing": func(t *testing.T, w *world) { require.NoError(t, w.mem.Delete(t.Context(), w.key(SnapName(3)))) },
		"corrupt": func(_ *testing.T, w *world) { w.mem.objects[w.key(SnapName(3))][30] ^= 1 },
		"cut": func(_ *testing.T, w *world) {
			w.mem.objects[w.key(SnapName(3))] = w.mem.objects[w.key(SnapName(3))][:40]
		},
		"not gzip":   func(t *testing.T, w *world) { w.plant(t, SnapName(3), []byte("{}")) },
		"newer form": func(t *testing.T, w *world) { w.plant(t, SnapName(3), zipped(t, `{"v":2,"head":3,"files":0}`+"\n")) },
		"new field": func(t *testing.T, w *world) {
			w.plant(t, SnapName(3), zipped(t, `{"v":1,"head":3,"files":0,"x":1}`+"\n"))
		},
		"too few files": func(t *testing.T, w *world) { w.plant(t, SnapName(3), zipped(t, `{"v":1,"head":3,"files":1}`+"\n")) },
		"other number":  func(t *testing.T, w *world) { w.plant(t, SnapName(3), zipped(t, `{"v":1,"head":2,"files":0}`+"\n")) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, true)
			want := state(t, history(t, w, true))
			spoil(t, w)
			require.Equal(t, want, state(t, w.space()))
		})
	}
}

func TestSnapshot_StoreAway_IsNotPassedOver(t *testing.T) {
	w := newWorld(t, true)
	history(t, w, true)
	w.mem.meet = func(op, key string) fault {
		if op == "get" && strings.Contains(key, "/snap/") {
			return broken
		}
		return fine
	}
	_, err := w.space().State(t.Context())
	require.Equal(t, "store_unavailable", refusal(t, err).Code)
}

func TestLog_MissingCorruptOrNewer_StopsTheSpace(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, w *world){
		"missing in the middle": func(t *testing.T, w *world) { require.NoError(t, w.mem.Delete(t.Context(), w.key(LogName(2)))) },
		"missing first":         func(t *testing.T, w *world) { require.NoError(t, w.mem.Delete(t.Context(), w.key(LogName(1)))) },
		"corrupt":               func(_ *testing.T, w *world) { w.mem.objects[w.key(LogName(4))][30] ^= 1 },
		"corrupt last":          func(_ *testing.T, w *world) { w.mem.objects[w.key(LogName(5))][30] ^= 1 },
		"newer form": func(t *testing.T, w *world) {
			w.plant(t, LogName(5), []byte(`{"v":2,"number":5,"what":"ever"}`))
		},
		"does not follow": func(t *testing.T, w *world) {
			w.plant(t, LogName(5), []byte(`{"v":1,"number":5,"at":"2026-03-01T12:00:00.000Z","author":"user","writer":"w",`+
				`"changes":[{"op":"delete","file":"`+ids.New("fil")+`"}]}`))
		},
		"strange name": func(t *testing.T, w *world) { w.plant(t, "log/7", []byte("x")) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, true)
			history(t, w, false)
			spoil(t, w)
			before := w.mem.under("")
			sp := w.space()
			_, err := sp.State(t.Context())
			require.Equal(t, "internal_error", refusal(t, err).Code)
			_, _, err = sp.Commit(t.Context(), "user", []Change{create("new", "x")})
			require.Equal(t, "internal_error", refusal(t, err).Code)
			_, err = sp.WriteSnapshot(t.Context())
			require.Error(t, err)
			w.clock.Add(2 * orphanAge)
			_, err = sp.RemoveOrphans(t.Context())
			require.Error(t, err)
			require.Equal(t, before, w.mem.under(""), "a stopped space is not written to and nothing of it is removed")
		})
	}
}

func TestSnapshot_AheadOfTheLog_StopsTheSpace(t *testing.T) {
	w := newWorld(t, true)
	history(t, w, true)
	for n := range 5 {
		require.NoError(t, w.mem.Delete(t.Context(), w.key(LogName(uint64(n+1)))))
	}
	require.Equal(t, uint64(3), state(t, w.space()).Head)
	w.mem.objects[w.key(SnapName(3))][30] ^= 1
	_, err := w.space().State(t.Context())
	require.ErrorIs(t, err, ErrLog, "a space with a snapshot and no readable state is not an empty space")
}

func TestLog_RemovedBehindANewerSnapshot_AHeldStateReloads(t *testing.T) {
	w := newWorld(t, true)
	behind := w.space()
	writer := w.space()
	must(t, writer, create("a", "1"))
	state(t, behind)
	must(t, writer, create("b", "1"))
	must(t, writer, create("c", "1"))
	_, err := writer.WriteSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, w.mem.Delete(t.Context(), w.key(LogName(2))))
	require.Equal(t, uint64(3), state(t, behind).Head)
}

func TestUpToDate_HeadHintAvoidsListing(t *testing.T) {
	w := newWorld(t, true)
	reader, writer := w.space(), w.space()
	must(t, writer, create("a", "1"))
	state(t, reader)
	lists, gets := len(w.mem.lists), len(w.mem.gets)
	state(t, reader)
	require.Len(t, w.mem.lists, lists)
	require.Equal(t, []string{w.key(LogName(2))}, w.mem.gets[gets:])
	// A hint that is old, ahead, nonsense or gone never hides a commit.
	for i, hint := range []string{"1", "99", "x", ""} {
		must(t, writer, create(ids.New("x"), "1"))
		require.NoError(t, w.cache.Set(t.Context(), "muninn:head:"+w.id.Owner(), hint, time.Hour))
		require.Equal(t, uint64(i+2), state(t, reader).Head, hint)
	}
	// The hint agrees with what the reader holds and is wrong: the next commit is there.
	must(t, writer, create("late", "1"))
	require.NoError(t, w.cache.Set(t.Context(), "muninn:head:"+w.id.Owner(), "5", time.Hour))
	require.Equal(t, uint64(6), state(t, reader).Head)
}

func TestState_DroppedAfterHoldAndBySize(t *testing.T) {
	w := newWorld(t, true)
	s := w.copyOf()
	s.Hold = func() time.Duration { return time.Minute }
	sp := s.Space(w.id, w.header)
	must(t, sp, create("a", "1"))
	require.NotNil(t, sp.held())
	w.clock.Add(time.Minute)
	s.Sweep()
	require.Zero(t, s.order.Len())
	require.Zero(t, s.bytes)
	s.CacheBytes = func() int64 { return 1 }
	require.Equal(t, uint64(1), state(t, sp).Head)
	require.Zero(t, s.order.Len())
}

func TestOrphanVersionObject_RemovedAfterAnHour(t *testing.T) {
	w := newWorld(t, true)
	sp := history(t, w, false)
	// The bytes of a writer that died before its commit.
	dead, err := VersionName(ids.New("fil"), 1)
	require.NoError(t, err)
	w.plant(t, dead, []byte("never committed"))
	named := len(state(t, sp).Objects())
	require.Len(t, w.mem.under(w.key("v/")), named+2, "the dropped version's object is there too")
	w.clock.Add(orphanAge)
	n, err := sp.RemoveOrphans(t.Context())
	require.NoError(t, err)
	require.Zero(t, n)
	w.clock.Add(time.Second)
	n, err = sp.RemoveOrphans(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Len(t, w.mem.under(w.key("v/")), named)
	whole(t, sp, state(t, sp))
}

func TestCommit_SlowWriter_GivesUpBeforeItsObjectsCanBeRemoved(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp := w.space()
		between(w, func() { w.clock.Add(commitWithin) })
		_, _, err := sp.Commit(t.Context(), "user", []Change{create("x", "slow")})
		require.Equal(t, "too_slow", refusal(t, err).Details["reason"])
		require.Empty(t, w.mem.under(w.key("log/")))
		require.Empty(t, w.mem.under(w.key("v/")))
		between(w, func() { w.clock.Add(commitWithin - time.Second) })
		must(t, sp, create("x", "slow enough"))
	})
}

// The bytes a commit names are in the store when the commit is written.
func TestCommit_BytesBeforeTheCommit(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		var order []string
		w.mem.after = func(op, key string) {
			if op == "put" || op == "create" {
				order = append(order, strings.Split(strings.TrimPrefix(key, w.key("")), "/")[0])
			}
		}
		must(t, w.space(), create("a", "1"), create("b", "2"))
		require.Equal(t, []string{"v", "v", "log"}, order)
	})
}

func TestCommit_NoPlaintextAndNoKeyOutside(t *testing.T) {
	var logs bytes.Buffer
	logx.Setup(&logs, "store", true)
	defer logx.Setup(io.Discard, "", false)
	w := newWorld(t, true)
	sp := w.space()
	secrets := []string{"a very private path", "the private body", "private-idempotency-key"}
	_, _, err := sp.Commit(t.Context(), "user", []Change{create(secrets[0], secrets[1])}, Idempotent(secrets[2]))
	require.NoError(t, err)
	_, _, errAgain := sp.Commit(t.Context(), "user", []Change{create(secrets[0], secrets[1])})
	_, err = sp.WriteSnapshot(t.Context())
	require.NoError(t, err)
	w.mem.objects[w.key(LogName(1))][30] ^= 1
	w.mem.objects[w.key(SnapName(1))][30] ^= 1
	_, errBroken := w.space().State(t.Context())
	outside := logs.String() + errAgain.Error() + errBroken.Error() + string(w.queue.Sent("")[0].Data)
	for k, o := range w.mem.objects {
		outside += k + string(o)
	}
	for _, k := range []string{"muninn:head:", "muninn:size:"} {
		v, _, err := w.cache.Get(t.Context(), k+w.id.Owner())
		require.NoError(t, err)
		outside += v
	}
	for _, v := range w.keys.m {
		secrets = append(secrets, v[0])
	}
	testkit.AssertNoSecrets(t, []byte(outside), secrets...)
	require.Contains(t, logs.String(), "muninn.snapshot.passed_over")
}

func TestLock(t *testing.T) {
	w := newWorld(t, false)
	l := &CacheLock{Cache: w.cache, Clock: w.clock, Wait: func(_ context.Context, d time.Duration) error {
		w.clock.Add(d)
		return nil
	}}
	owner := w.id.Owner()
	began := time.Now()
	held, err := l.Take(t.Context(), owner)
	require.NoError(t, err)
	end, ok := held.Deadline()
	require.True(t, ok)
	require.LessOrEqual(t, end.Sub(began), lockHold+10*time.Second, "the holder's context ends after 5 s") // the real clock: room for a slow machine
	require.True(t, held.Still())
	v, _, err := w.cache.Get(t.Context(), "muninn:commit:"+owner)
	require.NoError(t, err)
	require.Len(t, v, 26)
	life, _ := w.cache.Life("muninn:commit:" + owner)
	require.Equal(t, lockLife, life)

	// Another waits 5 s and gives up.
	from := w.clock.Now()
	_, err = l.Take(t.Context(), owner)
	require.Equal(t, "cache_unavailable", refusal(t, err).Code)
	require.GreaterOrEqual(t, w.clock.Now().Sub(from), lockWait)
	require.Less(t, w.clock.Now().Sub(from), lockWait+time.Second)

	// A holder whose lock has ended and was taken again does not release the other's.
	w.clock.Add(lockLife)
	next, err := l.Take(t.Context(), owner)
	require.NoError(t, err)
	require.False(t, held.Still())
	held.Release()
	require.True(t, next.Still())
	next.Release()
	_, found, err := w.cache.Get(t.Context(), "muninn:commit:"+owner)
	require.NoError(t, err)
	require.False(t, found)
	require.Error(t, next.Err())

	w.cache.SetDown(true)
	_, err = l.Take(t.Context(), owner)
	require.Equal(t, "cache_unavailable", refusal(t, err).Code)
}

func TestLock_AnUnansweredWriteKeepsTheLock(t *testing.T) {
	w := newWorld(t, false)
	sp := w.space()
	w.mem.meet = func(op, key string) fault {
		if op == "put" && strings.Contains(key, "/log/") {
			return broken
		}
		return fine
	}
	_, _, err := sp.Commit(t.Context(), "user", []Change{create("a", "1")})
	require.Error(t, err)
	_, found, err := w.cache.Get(t.Context(), "muninn:commit:"+w.id.Owner())
	require.NoError(t, err)
	require.True(t, found, "the write may still arrive, so nobody gets the lock before it ends by itself")
}

func TestWithoutConditionalWrites_CacheDown_NothingIsWritten(t *testing.T) {
	w := newWorld(t, false)
	w.cache.SetDown(true)
	_, _, err := w.space().Commit(t.Context(), "user", []Change{create("a", "1")})
	require.Equal(t, "cache_unavailable", refusal(t, err).Code)
	require.Empty(t, w.mem.under(w.key("log/")))
	require.Empty(t, w.mem.under(w.key("v/")))
}

// What an emptied cache can do: two writers take one number and the second write stands. The copy that held the
// first one must not go on from it.
func TestWithoutConditionalWrites_AReplacedCommit_IsNotBuiltOn(t *testing.T) {
	w := newWorld(t, false)
	a := w.space()
	must(t, a, create("first", "1"))
	other := newWorld(t, false)
	other.id, other.header, other.keys = w.id, w.header, w.keys
	must(t, other.space(), create("second", "2"))
	w.mem.objects[w.key(LogName(1))] = other.mem.objects[w.key(LogName(1))]
	w.mem.objects[w.key("")+strings.TrimPrefix(other.mem.under(w.key("v/"))[0], w.key(""))] =
		other.mem.objects[other.mem.under(w.key("v/"))[0]]
	must(t, a, create("third", "3"))
	st := state(t, a)
	require.Equal(t, state(t, w.space()), st)
	require.Contains(t, st.ByPath, "second")
	require.NotContains(t, st.ByPath, "first")
}
