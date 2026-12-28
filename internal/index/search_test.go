package index

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/embed/embedtest"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/stretchr/testify/require"
)

// inIndex is what the index of a space says of itself, and the file of each of its pieces with the piece's text.
type inIndex struct {
	meta    search.Meta
	pieces  map[string][]string
	pending int
	vectors int
}

func (w *world) index(owner string) inIndex {
	w.t.Helper()
	ctx, sp := context.Background(), w.open(w.spaces(), owner)
	st, err := sp.State(ctx)
	require.NoError(w.t, err)
	out := inIndex{pieces: map[string][]string{}}
	file := st.At(domain.SearchFile)
	if file == nil {
		return out
	}
	v := file.Versions[len(file.Versions)-1]
	body, err := sp.OpenObject(ctx, v.Object)
	require.NoError(w.t, err)
	defer func() { _ = body.Close() }()
	f, err := sqlbox.Load(body, v.Size)
	require.NoError(w.t, err)
	defer f.Close()
	d, err := sqlbox.OpenRead(ctx, f)
	require.NoError(w.t, err)
	defer d.Close()
	out.meta, err = search.ReadMeta(ctx, d)
	require.NoError(w.t, err)
	require.NoError(w.t, d.Each(ctx, sqlbox.Stmt{SQL: "SELECT file, text FROM piece"}, func(r sqlbox.Row) bool {
		id := string(r.Bytes(0))
		out.pieces[id] = append(out.pieces[id], string(r.Bytes(1)))
		return true
	}))
	require.NoError(w.t, d.Each(ctx, sqlbox.Stmt{SQL: "SELECT count(*) FROM pending_embed"}, func(r sqlbox.Row) bool {
		out.pending = int(r.Int(0))
		return true
	}))
	if folder := vec.FolderAt(st, domain.SearchCollection); folder.Live() {
		set := w.set(owner, domain.SearchCollection)
		zero := make([]float32, set.What.Dimension)
		zero[0] = 1
		b, err := sqlbox.Vector(zero, len(zero))
		require.NoError(w.t, err)
		hits, err := set.Nearest(ctx, b, 1000, nil)
		require.NoError(w.t, err)
		out.vectors = len(hits)
	}
	return out
}

func alerts(w *world, subject, key string) int {
	n := 0
	for _, m := range w.queue.Sent(subject) {
		if strings.Contains(string(m.Message.Data), `"`+key+`"`) {
			n++
		}
	}
	return n
}

func TestIndex_FollowsTheSpace(t *testing.T) {
	w := newWorld(t)
	to := w.copyOf()
	w.follow(to)
	require.Nil(t, w.state(w.owner).At(domain.SearchFile), "a space without a text has no index")

	r := w.commit(w.owner, put("a.md", []byte("# A\nxylophone words")), put("b.txt", []byte("plain")), put("c.bin", []byte{0, 1, 2}))
	a, b := r[0].File, r[1].File
	head := w.state(w.owner).Head
	w.follow(to)
	got := w.index(w.owner)
	require.Equal(t, map[string][]string{a: {"xylophone words"}, b: {"plain"}}, got.pieces)
	require.Equal(t, head, got.meta.Commit, "the commit whose files are in it")
	w.whole(w.owner, true)

	// A new version, a moved file, a file in the trash.
	w.commit(w.owner, space.Change{Op: domain.OpPut, FileID: a, Path: "a.md", Base: 1, Body: strings.NewReader("zanzibar words"), Size: 14},
		space.Change{Op: domain.OpDelete, FileID: b, Base: 1})
	w.follow(to)
	require.Equal(t, map[string][]string{a: {"zanzibar words"}}, w.index(w.owner).pieces)

	// A purged file is in no object of the space, the ones of the index neither.
	w.commit(w.owner, space.Change{Op: domain.OpPurge, FileID: a, Base: 2})
	w.follow(to)
	require.Empty(t, w.index(w.owner).pieces)
	for name, body := range w.plain(w.owner) {
		if strings.HasPrefix(name, "v/"+a) {
			continue // the objects of the file itself are the purge's, which this change did not do
		}
		for _, word := range []string{"zanzibar", "xylophone", "words"} {
			if bytes.Contains(body, []byte(word)) {
				t.Errorf("%s still has %q", name, word)
			}
		}
	}
}

func TestIndexCommit_DoesNotTriggerItself(t *testing.T) {
	w := newWorld(t)
	h := embedtest.New(t)
	w.embed = h.Client()
	to := w.copyOf()
	w.commit(w.owner, put("a.md", []byte("some words")))
	w.follow(to)
	w.follow(to)
	head, calls := w.state(w.owner).Head, len(h.Calls())
	require.Equal(t, 1, calls)
	for range 5 {
		w.follow(to)
	}
	require.Equal(t, head, w.state(w.owner).Head, "nothing changed, and yet it wrote")
	require.Empty(t, h.Calls())
	in, err := w.cache.SMembers(t.Context(), waitingKey)
	require.NoError(t, err)
	require.Empty(t, in)

	// A change that is about no text writes no index, and the index still counts as current.
	w.commit(w.owner, put("c.bin", []byte{0, 1, 2}))
	w.follow(to)
	require.Equal(t, head+1, w.state(w.owner).Head)
	v, _, err := w.cache.Get(t.Context(), search.SeenKey(w.owner))
	require.NoError(t, err)
	require.Equal(t, head+1, search.SeenHead(v))
}

// A space is followed also when its message was lost: the daily walk finds it.
func TestIndex_WithoutAMessage(t *testing.T) {
	w := newWorld(t)
	r := w.commit(w.owner, put("a.md", []byte("some words")))
	w.days(w.copyOf(), 1)
	require.Contains(t, w.index(w.owner).pieces, r[0].File)
}

func TestIndex_ManyFilesAreManyCommits(t *testing.T) {
	w := newWorld(t)
	var all []space.Change
	want := 0
	for n := range 7 {
		all = nil
		for i := range 90 {
			all = append(all, put(strings.Repeat("d", n+1)+"/"+string(rune('a'+i%26))+strings.Repeat("x", i/26)+".md", []byte("words")))
			want++
		}
		w.commit(w.owner, all...)
	}
	w.follow(w.copyOf())
	got := w.index(w.owner)
	require.Len(t, got.pieces, want)
	require.Greater(t, want, roundFiles)
	require.NotZero(t, got.meta.Commit)
}

// Two copies at once, and a user who writes meanwhile: the index has every file once, and nothing of the user is lost.
func TestIndex_IsReplacedUnderIt(t *testing.T) {
	w := newWorld(t)
	first := w.commit(w.owner, put("a.md", []byte("first")))[0].File
	second, wrote := "", false
	w.mem.hooks(nil, func(op, key string) {
		if op == "put" && !wrote && strings.Contains(key, "/v/") {
			wrote = true
			second = w.commit(w.owner, put("b.md", []byte("second")))[0].File
		}
	})
	w.follow(w.copyOf())
	w.mem.hooks(nil, nil)
	require.True(t, wrote)
	w.follow(w.copyOf())
	require.Equal(t, map[string][]string{first: {"first"}, second: {"second"}}, w.index(w.owner).pieces)
}

// One that does not read is built again from the files, with new vectors.
func TestIndex_ThatIsBroken_IsBuiltAgain(t *testing.T) {
	w := newWorld(t)
	w.embed = embedtest.New(t).Client()
	to := w.copyOf()
	a := w.commit(w.owner, put("a.md", []byte("first")))[0].File
	w.follow(to)
	old := w.state(w.owner).At(domain.SearchFile)
	bad := strings.Repeat("no table file ", 1000)
	_, _, err := w.open(w.users, w.owner).Commit(t.Context(), space.Muninn, []space.Change{{Op: domain.OpPurge, FileID: old.ID, Base: old.Newest()},
		{Op: domain.OpPut, Path: domain.SearchFile, Kind: domain.KindTable, Body: strings.NewReader(bad), Size: int64(len(bad))}})
	require.NoError(t, err)
	require.NoError(t, w.cache.Del(t.Context(), search.SeenKey(w.owner)))
	w.follow(to)
	w.follow(to)
	got := w.index(w.owner)
	require.Equal(t, map[string][]string{a: {"first"}}, got.pieces)
	require.Equal(t, 1, got.vectors)
	require.Zero(t, got.pending)
}

func TestIndex_InAFullSpace(t *testing.T) {
	w := newWorld(t)
	w.commit(w.owner, put("a.md", []byte("first")))
	w.limit = 10
	w.follow(w.copyOf())
	require.Len(t, w.index(w.owner).pieces, 1)
}

func TestVectors_OfEachPiece(t *testing.T) {
	w := newWorld(t)
	h := embedtest.New(t)
	w.embed = h.Client()
	to := w.copyOf()
	a := w.commit(w.owner, put("a.md", []byte("# Title\nthe text")))[0].File
	w.follow(to)
	got := w.index(w.owner)
	require.Equal(t, 1, got.vectors)
	require.Zero(t, got.pending)
	require.Equal(t, embedtest.Name, got.meta.EmbedName)
	require.Equal(t, 64, got.meta.Dimension)
	require.Equal(t, []embedtest.Call{{Tag: embed.Index, Model: embedtest.Name, Texts: []string{"Title\n\nthe text"}}}, h.Calls())
	require.Equal(t, embedtest.Name, w.set(w.owner, domain.SearchCollection).What.EmbedName)

	// Only what changed is paid for again, and the vector of the old text is gone.
	w.commit(w.owner, put("b.md", []byte("other")), space.Change{Op: domain.OpPut, FileID: a, Path: "a.md", Base: 1, Body: strings.NewReader("one\n# T\ntwo"), Size: 11})
	w.follow(to)
	require.Equal(t, 3, w.index(w.owner).vectors)
	n := 0
	for _, c := range h.Calls() {
		n += len(c.Texts)
	}
	require.Equal(t, 3, n)
	w.commit(w.owner, space.Change{Op: domain.OpDelete, FileID: a, Base: 2})
	w.follow(to)
	require.Equal(t, 1, w.index(w.owner).vectors)
	require.Empty(t, h.Calls())
}

func TestNameUnset_EverythingElseWorks(t *testing.T) {
	w := newWorld(t)
	h := embedtest.New(t)
	h.Name = ""
	w.embed = h.Client()
	to := w.copyOf()
	w.commit(w.owner, put("a.md", []byte("first")))
	w.follow(to)
	got := w.index(w.owner)
	require.Len(t, got.pieces, 1)
	require.Zero(t, got.pending)
	require.Empty(t, h.Calls())
	require.Zero(t, alerts(w, alert.Raised, embedAlert))

	// Once there is a name, all that was there before gets its vectors.
	h.Set(func(h *embedtest.Huginn) { h.Name = embedtest.Name })
	w.days(to, 1)
	w.follow(to)
	require.Equal(t, 1, w.index(w.owner).vectors)
}

func TestRefused_DelaysDoesNotFailWrite(t *testing.T) {
	w := newWorld(t)
	h := embedtest.New(t)
	h.Status = 429
	w.embed = h.Client()
	to := w.copyOf()
	w.commit(w.owner, put("a.md", []byte("first")))
	w.follow(to)
	got := w.index(w.owner)
	require.Len(t, got.pieces, 1, "the words are found")
	require.Equal(t, 1, got.pending)
	require.Len(t, h.Calls(), 1)
	w.follow(to)
	require.Empty(t, h.Calls(), "it is not asked again at once")

	w.clock.Add(pendingAfter + time.Minute)
	w.follow(to)
	require.Equal(t, 1, alerts(w, alert.Raised, embedAlert))
	h.Set(func(h *embedtest.Huginn) { h.Status = 0 })

	// The service begins anew and the cache was emptied: the rows in the space say what is left.
	for k := range map[string]bool{embedKey: true, pendingKey(w.owner): true, search.SeenKey(w.owner): true} {
		require.NoError(t, w.cache.Del(t.Context(), k))
	}
	to = w.copyOf()
	w.days(to, 1)
	w.follow(to)
	require.Equal(t, 1, w.index(w.owner).vectors)
	require.Zero(t, w.index(w.owner).pending)
	w.follow(to)
	require.Equal(t, 1, alerts(w, alert.Cleared, embedAlert))
}

// One text that is not taken does not keep the others waiting.
func TestRefusedText_IsLeftOut(t *testing.T) {
	w := newWorld(t)
	h := embedtest.New(t)
	h.Refuse = "poison"
	w.embed = h.Client()
	w.commit(w.owner, put("a.md", []byte("first")), put("b.md", []byte("poison")), put("c.md", []byte("third")))
	w.follow(w.copyOf())
	got := w.index(w.owner)
	require.Equal(t, 2, got.vectors)
	require.Zero(t, got.pending)
	require.Len(t, got.pieces, 3)
}

func TestDimensionChange_RaisesAlert_NotWritten(t *testing.T) {
	for name, change := range map[string]func(*embedtest.Huginn){
		"another length": func(h *embedtest.Huginn) { h.Dimension = 32 },
		"another name":   func(h *embedtest.Huginn) { h.Name = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			h := embedtest.New(t)
			w.embed = h.Client()
			to := w.copyOf()
			w.commit(w.owner, put("a.md", []byte("first")))
			w.follow(to)
			h.Set(change)
			w.commit(w.owner, put("b.md", []byte("second")))
			w.follow(to)
			got := w.index(w.owner)
			require.Equal(t, 1, got.vectors)
			require.Equal(t, 1, got.pending)
			require.Equal(t, 64, got.meta.Dimension)
			require.Equal(t, 1, alerts(w, alert.Raised, otherAlert+"."+w.owner))

			// The owner orders the vectors anew.
			w.clock.Add(time.Second)
			w.order(search.ReindexMeaning)
			w.days(to, 1)
			w.follow(to)
			got = w.index(w.owner)
			require.Equal(t, 2, got.vectors)
			require.Equal(t, w.embed.Set(), got.meta.EmbedName)
			require.Equal(t, h.Dimension, got.meta.Dimension)
			require.Equal(t, 1, alerts(w, alert.Cleared, otherAlert+"."+w.owner))
			head := w.state(w.owner).Head
			w.follow(to)
			require.Equal(t, head, w.state(w.owner).Head, "one order is one rebuild")
		})
	}
}

// Without Huginn an order keeps the vectors, and what waits goes on waiting. It is followed once Huginn is back.
func TestReindex_WithoutANameKeepsTheVectors(t *testing.T) {
	for _, what := range []string{search.ReindexMeaning, search.ReindexAll} {
		t.Run(what, func(t *testing.T) {
			w := newWorld(t)
			h := embedtest.New(t)
			w.embed = h.Client()
			name := h.Name
			w.embed.Name = func() string { return name }
			to := w.copyOf()
			w.commit(w.owner, put("a.md", []byte("first")))
			w.follow(to)
			require.Equal(t, 1, w.index(w.owner).vectors)

			name = ""
			w.clock.Add(time.Second)
			w.order(what)
			w.days(to, 1)
			w.commit(w.owner, put("b.md", []byte("second")))
			w.follow(to)
			got := w.index(w.owner)
			require.Equal(t, 1, got.vectors)
			require.Equal(t, 1, got.pending)
			require.Len(t, got.pieces, 2, "the words go on")
			require.Equal(t, embedtest.Name, got.meta.EmbedName)
			require.Zero(t, alerts(w, alert.Raised, otherAlert+"."+w.owner))
			_ = h.Calls()

			name = embedtest.Name
			w.days(to, 1)
			w.follow(to)
			got = w.index(w.owner)
			require.Equal(t, 2, got.vectors)
			require.Zero(t, got.pending)
			n := 0
			for _, c := range h.Calls() {
				n += len(c.Texts)
			}
			require.Equal(t, 2, n, "the order is followed")
		})
	}
}

func TestReindex_All(t *testing.T) {
	w := newWorld(t)
	to := w.copyOf()
	w.commit(w.owner, put("a.md", []byte("first")))
	w.follow(to)
	was := w.state(w.owner).At(domain.SearchFile).ID
	w.clock.Add(time.Second)
	w.order(search.ReindexAll)
	w.days(to, 1)
	require.NotEqual(t, was, w.state(w.owner).At(domain.SearchFile).ID)
	require.Len(t, w.index(w.owner).pieces, 1)
}

// A space that cannot be followed is told after five minutes, and no more once it was.
func TestIndex_BehindIsTold(t *testing.T) {
	w := newWorld(t)
	to := w.copyOf()
	w.commit(w.owner, put("a.md", []byte("first")))
	w.told(to)
	w.mem.hooks(func(op, key string) error {
		if op == "put" && strings.Contains(key, "/v/") {
			return errors.New("no room")
		}
		return nil
	}, nil)
	require.NoError(t, to.Look(t.Context()))
	require.Zero(t, alerts(w, alert.Raised, behindAlert))
	w.clock.Add(behindAfter + time.Second)
	require.NoError(t, to.Look(t.Context()))
	require.Equal(t, 1, alerts(w, alert.Raised, behindAlert))
	w.mem.hooks(nil, nil)
	w.clock.Add(2 * time.Hour)
	require.NoError(t, to.Look(t.Context()))
	require.NoError(t, to.Look(t.Context()))
	require.Equal(t, 1, alerts(w, alert.Cleared, behindAlert))
	require.Len(t, w.index(w.owner).pieces, 1)
}

// What one space's index holds is made of that space alone.
func TestIndex_HoldsNoOtherSpace(t *testing.T) {
	w := newWorld(t)
	w.embed = embedtest.New(t).Client()
	other := w.user()
	mine := w.commit(w.owner, put("a.md", []byte("mine alone")))[0].File
	theirs := w.commit(other, put("a.md", []byte("theirs alone")))[0].File
	to := w.copyOf()
	w.follow(to)
	require.Equal(t, map[string][]string{mine: {"mine alone"}}, w.index(w.owner).pieces)
	require.Equal(t, map[string][]string{theirs: {"theirs alone"}}, w.index(other).pieces)
}

// What was forgotten is gone with its vector, not after a week: the segment that held it is written anew, and the old
// one's bytes are removed.
func TestForgotten_TheVectorGoesAtOnce(t *testing.T) {
	w := newWorld(t)
	h := embedtest.New(t)
	w.embed = h.Client()
	to := w.copyOf()
	var list []space.Change
	for i := range 20 { // so that one dead row is far less than one in five
		list = append(list, put("n"+strconv.Itoa(i)+".md", []byte("text "+strconv.Itoa(i))))
	}
	made := w.commit(w.owner, list...)
	w.follow(to)
	require.Equal(t, 20, w.index(w.owner).vectors)
	var old []string
	for _, f := range vec.FolderAt(w.state(w.owner), domain.SearchCollection).Files() {
		if !strings.HasSuffix(f.Path, ".json") {
			old = append(old, f.Versions[0].Object)
		}
	}
	require.Len(t, old, 1)
	_ = h.Calls()

	w.commit(w.owner, space.Change{Op: domain.OpPurge, FileID: made[3].File, Base: 1})
	w.follow(to)
	require.Equal(t, 19, w.index(w.owner).vectors)
	set := w.set(w.owner, domain.SearchCollection)
	require.NoError(t, set.Load(t.Context()))
	rows, _ := set.Dead()
	require.Zero(t, rows)
	_, err := w.open(w.spaces(), w.owner).OpenObject(t.Context(), old[0])
	require.Error(t, err, "the bytes that held the vector")
	require.Empty(t, h.Calls(), "the others are not paid for again")
}

// A call that fails while the texts are asked for one by one loses none that is paid for already.
func TestRefusedText_WhatIsPaidForIsKept(t *testing.T) {
	w := newWorld(t)
	h := embedtest.New(t)
	h.Refuse, h.Limit = "poison", "late"
	w.embed = h.Client()
	to := w.copyOf()
	w.commit(w.owner, put("a.md", []byte("# A\nfirst\n# B\npoison\n# C\nlate")))
	w.follow(to)
	got := w.index(w.owner)
	require.Equal(t, 1, got.vectors)
	require.Equal(t, 1, got.pending)
	_ = h.Calls()
	h.Set(func(h *embedtest.Huginn) { h.Limit = "" })
	w.days(to, 1)
	w.follow(to)
	require.Equal(t, 2, w.index(w.owner).vectors)
	for _, c := range h.Calls() {
		require.NotContains(t, strings.Join(c.Texts, "\n"), "first")
	}
}

// order has the index of every space built anew, as the route of the administrator does.
func (w *world) order(kind string) {
	w.t.Helper()
	_, _, err := w.orders.Start(context.Background(), domain.Order{Kind: kind, Number: w.clock.Now().UnixMilli()})
	require.NoError(w.t, err)
}

// An index that has grown to its largest size marks the space, and the mark goes when the index goes on.
func TestIndex_AtItsLargestSizeMarksTheSpace(t *testing.T) {
	w := newWorld(t)
	to := w.copyOf()
	w.commit(w.owner, put("a.md", []byte("first")))
	w.follow(to)
	marked := func() bool {
		_, ok, err := w.cache.Get(context.Background(), search.FullKey(w.owner))
		require.NoError(t, err)
		return ok
	}
	require.False(t, marked())
	was := w.memory
	w.memory = 1
	w.commit(w.owner, put("b.md", []byte("second")))
	w.follow(to)
	require.True(t, marked())
	w.memory = was
	w.clock.Add(time.Hour)
	w.commit(w.owner, put("c.md", []byte("third")))
	w.follow(to)
	require.False(t, marked())
}

// In a container of 384 MiB the service `index` has 224 MiB (internal/app). With that it indexes one commit of a space
// after the other, and an index file of 40 MiB still grows.
func TestIndex_InASmallContainer(t *testing.T) {
	w := newWorld(t)
	w.memory = 224 << 20
	to := w.copyOf()
	w.follow(to)
	size := func() int64 {
		f := w.state(w.owner).At(domain.SearchFile)
		require.NotNil(t, f)
		return f.Versions[len(f.Versions)-1].Size
	}
	indexed := func(path, text string) {
		t.Helper()
		r := w.commit(w.owner, put(path, []byte(text)))
		w.follow(to)
		require.NotEmpty(t, w.index(w.owner).pieces[r[0].File], path)
		require.Equal(t, w.state(w.owner).Head-1, w.index(w.owner).meta.Commit, path)
	}
	indexed("a.md", "first")
	indexed("b.md", "second")
	indexed("c.md", "third")

	// Words that are not there twice, so that the index of them is large.
	n := 0
	text := func() string {
		var b strings.Builder
		for b.Len() < 4<<20-100 {
			b.WriteString("w" + strconv.FormatInt(int64(n), 36))
			n++
			b.WriteString([]string{" ", " ", " ", "\n\n"}[n%4])
		}
		return b.String()
	}
	for i := 0; size() < 40<<20; i++ {
		require.Less(t, i, 20)
		indexed("large"+strconv.Itoa(i)+".txt", text())
	}
	was := size()
	indexed("large.txt", text())
	require.Greater(t, size(), was)
}
