package space

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

func (w *world) snapshot(t *testing.T) uint64 {
	t.Helper()
	n, err := w.space().WriteSnapshot(t.Context())
	require.NoError(t, err)
	return n
}

func (w *world) due(t *testing.T) bool {
	t.Helper()
	did, err := w.space().SnapshotIfDue(t.Context(), w.clock.Now())
	require.NoError(t, err)
	return did
}

func (w *world) compact(t *testing.T) Compacted {
	t.Helper()
	c, err := w.space().Compact(t.Context(), w.clock.Now())
	require.NoError(t, err)
	return c
}

// has gives the names under a folder of the space.
func (w *world) has(dir string) []string {
	var out []string
	for _, k := range w.mem.under(w.key(dir)) {
		out = append(out, strings.TrimPrefix(k, w.key("")))
	}
	return out
}

// plain is everything of the space as it is without the encryption, and the names of the objects.
func (w *world) plain(t *testing.T) string {
	t.Helper()
	key, err := w.holder().Open(t.Context(), w.id.Prefix(), w.header.KeySealed)
	require.NoError(t, err)
	var out strings.Builder
	for _, name := range append(w.has("log/"), append(w.has("snap/"), w.has("v/")...)...) {
		w.mem.mu.Lock()
		b := string(w.mem.objects[w.key(name)])
		w.mem.mu.Unlock()
		p, err := io.ReadAll(seal.Decrypt(key, w.id.Object(name), strings.NewReader(b)))
		require.NoError(t, err)
		if strings.HasPrefix(name, "snap/") {
			st, err := decodeSnapshot(p, 0+numberIn(t, name))
			require.NoError(t, err)
			for _, f := range st.Files {
				fmt.Fprintln(&out, f.Path, f.Tags, f.Front, f.Refs)
			}
		}
		out.WriteString(name + "\n" + string(p) + "\n")
	}
	return out.String()
}

func numberIn(t *testing.T, name string) (n uint64) {
	t.Helper()
	_, err := fmt.Sscanf(name[strings.LastIndexByte(name, '/')+1:], "%d", &n)
	require.NoError(t, err)
	return n
}

func TestSnapshot_Every200Commits(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	require.False(t, w.due(t), "a space without a commit has none")
	f := must(t, sp, create("a", "1"))[0].File
	for v := 1; v < 199; v++ {
		must(t, sp, update(f, v, "x"))
	}
	require.False(t, w.due(t))
	must(t, sp, update(f, 199, "x"))
	require.True(t, w.due(t))
	require.Equal(t, []string{SnapName(200)}, w.has("snap/"))
	require.False(t, w.due(t))
	for v := 200; v < 400; v++ {
		require.False(t, w.due(t))
		must(t, sp, update(f, v, "x"))
	}
	require.True(t, w.due(t))
	require.Equal(t, []string{SnapName(200), SnapName(400)}, w.has("snap/"))
	require.Equal(t, state(t, sp), state(t, w.space()))
}

// A space that is hardly written to gets its snapshot after a week, and then no more.
func TestSnapshot_OfAQuietSpace(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	must(t, sp, create("a", "1"))
	w.clock.Add(6 * day)
	must(t, sp, create("b", "1"))
	require.False(t, w.due(t))
	w.clock.Add(day)
	require.True(t, w.due(t), "the first of the commits is a week old")
	require.Equal(t, []string{SnapName(2)}, w.has("snap/"))
	w.clock.Add(100 * day)
	require.False(t, w.due(t), "there is nothing new")
	// A clock that goes back makes nothing old.
	must(t, sp, create("c", "1"))
	w.clock.Add(-101 * day)
	require.False(t, w.due(t))
}

// However seldom or often a space is written to, the name of a purged file is in no object 16 days later.
func TestCompact_NamesOfPurgedFilesGo_InTime(t *testing.T) {
	for _, writes := range [][]float64{{}, {13.9}, {6.9, 13.9}, {7.1, 14.5}, {3, 9, 15}, {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}} {
		w := newWorld(t, true)
		sp := w.space()
		f := must(t, sp, create("gone-name", "1"), create("kept", "1"))[0].File
		must(t, sp, on(domain.OpPurge, f, 1))
		at := 0.0
		to := func(d float64) {
			w.clock.Add(time.Duration((d - at) * float64(day)))
			at = d
		}
		for d := 1; d <= 16; d++ {
			for len(writes) > 0 && writes[0] < float64(d) {
				to(writes[0])
				must(t, sp, create(fmt.Sprint("new", at), "1"))
				w.due(t)
				writes = writes[1:]
			}
			to(float64(d))
			w.due(t)
			w.compact(t)
		}
		require.NotContains(t, w.plain(t), "gone-name", "%v", w.has(""))
		require.Contains(t, w.plain(t), "kept")
	}
}

// Of the snapshots two stay, and the commits after the older one. Nothing that is kept needs more: every kept version
// can be read and brought back, those from before both snapshots among them.
func TestOldLogAndSnapshots_Removed_WhenNothingKeptNeedsThem(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp := w.space()
		r := must(t, sp, create("a.md", "#one"), create("b", "b1"))
		a, b := r[0].File, r[1].File
		must(t, sp, update(a, 1, "#two"))
		w.snapshot(t) // 2
		must(t, sp, update(a, 2, "#three"))
		must(t, sp, on(domain.OpDelete, b, 1))
		w.snapshot(t) // 4
		must(t, sp, update(a, 3, "#four"))
		w.snapshot(t) // 5
		must(t, sp, create("c", "c1"))
		before := state(t, w.space())

		w.clock.Add(time.Hour)
		require.Equal(t, Compacted{Snapshots: 1}, w.compact(t), "a commit that a slow writer may look for stays")
		require.Equal(t, before, state(t, w.space()))
		w.clock.Add(2 * time.Hour)
		require.Equal(t, Compacted{Log: 4}, w.compact(t))
		require.Equal(t, []string{SnapName(4), SnapName(5)}, w.has("snap/"))
		require.Equal(t, []string{LogName(5), LogName(6)}, w.has("log/"))
		require.Equal(t, Compacted{}, w.compact(t), "a second time finds nothing")
		require.Equal(t, before, state(t, w.space()))

		fresh := w.space()
		whole(t, fresh, state(t, fresh))
		for n, text := range []string{"#one", "#two", "#three", "#four"} {
			back := on(domain.OpRestore, a, 4+n)
			back.Version = n + 1
			must(t, fresh, back)
			f := state(t, w.space()).Files[a]
			require.Equal(t, text, content(t, fresh, f.Versions[len(f.Versions)-1].Object))
			require.Equal(t, []string{text[1:]}, f.Tags)
		}
		must(t, fresh, on(domain.OpRestore, b, 1))
		require.Equal(t, "b1", content(t, fresh, state(t, w.space()).Files[b].Versions[0].Object))

		// What the change feed is asked for and is not there any more is told, and never left out.
		_, err := fresh.Commits(t.Context(), 2, 6, 6)
		require.Equal(t, "changes_gone", refusal(t, err).Code)
	})
}

// The name of a purged file, its tags and what it said are in no object any more, when nobody writes and also when
// somebody does. The bytes go at once.
func TestCompact_NamesOfPurgedFilesGo(t *testing.T) {
	for name, busy := range map[string]bool{"quiet": false, "busy": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, true)
			sp := w.space()
			other := must(t, sp, create("other.md", "#kept"))[0].File
			f := must(t, sp, create("a-secret-name.md", "---\nfront: secret-front\n---\n#secret-tag secret-text"))[0].File
			must(t, sp, on(domain.OpPurge, f, 1))
			require.NoError(t, sp.RemoveFiles(t.Context(), []string{f}))
			require.NotContains(t, w.plain(t), "secret-text")
			require.Contains(t, w.plain(t), "a-secret-name", "the log still has it")
			version := 1
			for d := 0; d < 15; d++ {
				w.clock.Add(day)
				if busy {
					must(t, sp, update(other, version, "#kept"))
					version++
				}
				retain(t, w.space())
				w.due(t)
				w.compact(t)
			}
			all := w.plain(t)
			for _, part := range []string{"secret-name", "secret-tag", "secret-front", "secret-text"} {
				require.NotContains(t, all, part)
			}
			require.Contains(t, all, "#kept")
			require.Equal(t, "#kept", content(t, sp, state(t, w.space()).Files[other].Versions[version-1].Object))
			must(t, w.space(), create("new", "1"))
		})
	}
}

// The newest snapshot that is damaged does not bring back what was removed after the older one.
func TestCompact_ADamagedSnapshotBringsNothingBack(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	f := must(t, sp, create("gone", "1"))[0].File
	must(t, sp, create("kept", "1"))
	w.snapshot(t)
	must(t, sp, on(domain.OpPurge, f, 1))
	newest := w.snapshot(t)
	w.clock.Add(3 * time.Hour)
	w.compact(t)
	before := state(t, w.space())
	w.mem.objects[w.key(SnapName(newest))][30] ^= 1
	require.Equal(t, before, state(t, w.space()))
	require.NotContains(t, state(t, w.space()).Files, f)

	// It is written anew, and until then nothing that is still needed goes.
	for range 3 {
		w.clock.Add(8 * day)
		w.due(t)
		w.compact(t)
		require.Equal(t, before.Files, state(t, w.space()).Files)
	}
	require.Equal(t, []string{SnapName(newest)}, w.has("snap/"))
	_, err := w.space().readSnapshot(t.Context(), w.open(t), newest)
	require.NoError(t, err)
}

func (w *world) open(t *testing.T) []byte {
	t.Helper()
	key, err := w.holder().Open(t.Context(), w.id.Prefix(), w.header.KeySealed)
	require.NoError(t, err)
	return key
}

// A snapshot that a newer release wrote: this one does not know what is safe to remove.
func TestCompact_ANewerFormStopsIt(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	for n := range 4 {
		must(t, sp, create(fmt.Sprint(n), "1"))
		w.snapshot(t)
	}
	w.plant(t, SnapName(4), zipped(t, `{"v":2,"head":4,"files":0}`+"\n"))
	newer := string(w.mem.objects[w.key(SnapName(4))])
	w.clock.Add(30 * day)
	require.Equal(t, Compacted{}, w.compact(t))
	require.Len(t, w.has("snap/"), 4)
	require.Equal(t, newer, string(w.mem.objects[w.key(SnapName(4))]), "it is not written over")
}

// A snapshot that reads and does not say what the one before it and the log say: a fault of this program, or of
// another. Nothing goes, so that either can still be read.
func TestCompact_ASnapshotThatDiffers(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	must(t, sp, create("a", "1"))
	w.snapshot(t)
	must(t, sp, create("b", "1"))
	st := state(t, sp)
	w.snapshot(t)
	f := st.Files[st.ByPath["b"]]
	was := f.Path
	f.Path = "c"
	b, err := encodeSnapshot(st)
	f.Path = was
	require.NoError(t, err)
	w.plant(t, SnapName(2), b)
	before := w.has("")
	w.clock.Add(30 * day)
	_, err = w.space().Compact(t.Context(), w.clock.Now())
	require.Error(t, err)
	require.Equal(t, before, w.has(""))
}

// A writer that began before the space went on and its old commits were removed: what it writes is not lost in a number
// that nobody reads any more.
func TestCompact_ASlowWriterLosesNothing(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		slow, other := w.space(), w.space()
		must(t, slow, create("a", "1"))
		once := false
		w.mem.after = func(op, key string) {
			if once || op != "put" || !strings.Contains(key, "/v/") {
				return
			}
			once = true
			w.mem.after = nil
			for n := range 3 {
				must(t, other, create(fmt.Sprint(n), "x"))
				w.snapshot(t)
			}
			w.clock.Add(commitWithin - time.Minute)
			w.compact(t)
		}
		must(t, slow, create("slow", "written"))
		require.True(t, once)
		st := state(t, w.space())
		require.EqualValues(t, 5, st.Head)
		require.NotNil(t, st.At("slow"))
		require.Equal(t, st, state(t, slow))
	})
}

// A state that is held from before the quiet space was compacted is still brought up to date.
func TestCompact_AHeldStateFollows(t *testing.T) {
	w := newWorld(t, true)
	reader, writer, other := w.space(), w.space(), w.space()
	must(t, other, create("a", "1"))
	state(t, reader)
	state(t, writer)
	must(t, other, create("b", "1"))
	must(t, other, create("c", "1"))
	for range 2 {
		w.clock.Add(8 * day)
		w.due(t)
		w.compact(t)
	}
	require.Equal(t, []string{LogName(3)}, w.has("log/"))
	require.Equal(t, []string{SnapName(3)}, w.has("snap/"))
	require.EqualValues(t, 3, state(t, reader).Head)
	must(t, writer, create("d", "1"))
	require.EqualValues(t, 4, state(t, w.space()).Head)
	require.Len(t, state(t, w.space()).Files, 4)
}

// A load that has listed the snapshots while they go gets the state as it is, or is told to try again: never less than
// there is, and never that the space is broken.
func TestLoad_WhileOldOnesGo(t *testing.T) {
	for name, c := range map[string]struct {
		times int
		in    string
	}{"once, before the snapshots are read": {1, "/snap/"}, "once, before the log is read": {1, "/log/"}, "for ever": {1000, "/snap/"}} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, true)
			writer := w.space()
			must(t, writer, create("first", "1"))
			w.snapshot(t)
			must(t, writer, create("second", "1"))
			made, inside := 0, false
			w.mem.after = func(op, key string) {
				if inside || made >= c.times || op != "list" || !strings.Contains(key, c.in) {
					return
				}
				inside = true
				made++
				for range 3 {
					must(t, writer, create(ids.New("x"), "1"))
					w.snapshot(t)
				}
				w.clock.Add(3 * time.Hour)
				w.compact(t)
				inside = false
			}
			st, err := w.space().State(t.Context())
			w.mem.after = nil
			if c.times > 1 {
				require.Equal(t, "store_unavailable", refusal(t, err).Code)
				require.Equal(t, 3, made, "not for ever")
				return
			}
			require.NoError(t, err)
			require.Equal(t, state(t, w.space()).Files, st.Files)
			require.Len(t, st.Files, 5)
		})
	}
}

// Whatever request to the store fails or is not answered, and wherever the pass is stopped, the space is whole after
// it, and the next pass ends the work.
func TestCompact_StopsAnywhere(t *testing.T) {
	prepare := func(t *testing.T) (*world, *domain.State) {
		w := newWorld(t, true)
		sp := w.space()
		f := must(t, sp, create("a", "1"))[0].File
		for n := 1; n < 8; n++ {
			must(t, sp, update(f, n, "x"))
			if n%2 == 0 {
				w.snapshot(t)
			}
		}
		w.clock.Add(8 * day)
		return w, state(t, w.space())
	}
	pass := func(ctx context.Context, w *world) error {
		sp := w.space()
		if _, err := sp.SnapshotIfDue(ctx, w.clock.Now()); err != nil {
			return err
		}
		_, err := sp.Compact(ctx, w.clock.Now())
		return err
	}
	for _, how := range []string{"fails", "is lost", "is the last"} {
		ended := false
		for step := 1; !ended; step++ {
			require.Less(t, step, 100)
			w, before := prepare(t)
			ctx, stop := context.WithCancel(t.Context())
			n := 0
			if how == "is the last" {
				w.mem.after = func(string, string) {
					if n++; n == step {
						stop()
					}
				}
			} else {
				w.mem.meet = func(op, _ string) fault {
					if n++; n == step {
						if how == "is lost" && writes(op) {
							return lost
						}
						return broken
					}
					return fine
				}
			}
			err := pass(ctx, w)
			ended = n < step
			stop()
			w.mem.settle()
			if how == "fails" && !ended {
				require.Error(t, err)
			}
			require.Equal(t, before, state(t, w.space()), "%s %d", how, step)
			require.NoError(t, pass(t.Context(), w))
			require.Len(t, w.has("snap/"), 2)
			require.Equal(t, []string{LogName(8)}, w.has("log/"))
			require.Equal(t, before, state(t, w.space()))
		}
	}
}
