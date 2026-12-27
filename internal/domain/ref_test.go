package domain

import (
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// note is a put of a note with these names as links.
func note(file, path string, version int, names ...string) Entry {
	e := put(file, path, version, 1)
	e.Kind = "note"
	for _, n := range names {
		e.Refs = append(e.Refs, Ref{How: RefLink, Name: n})
	}
	return e
}

// bound makes these files and then a note at from that links to name, and gives the path the link was bound to.
func bound(t *testing.T, from, name string, paths ...string) string {
	t.Helper()
	s := NewState()
	at := map[string]string{}
	var changes []Entry
	for _, p := range paths {
		id := fil()
		at[id] = p
		changes = append(changes, put(id, p, 1, 1))
	}
	if len(changes) > 0 {
		apply(t, s, changes...)
	}
	n := fil()
	apply(t, s, note(n, from, 1, name))
	return at[s.Files[n].Refs[0].To]
}

func TestBind_ExactPath(t *testing.T) {
	require.Equal(t, "a/b.md", bound(t, "x/n.md", "a/b", "x/a/b.md", "a/b.md"))
	require.Equal(t, "a/B.md", bound(t, "n.md", "A/b.md", "a/B.md"), "case does not matter")
	require.Equal(t, "img/cat.png", bound(t, "n.md", "img/cat.png", "img/cat.png"))
}

func TestBind_RelativeToTheNotesFolder(t *testing.T) {
	require.Equal(t, "x/a/b.md", bound(t, "x/n.md", "a/b", "y/a/b.md", "x/a/b.md"))
	require.Equal(t, "a/b.md", bound(t, "x/n.md", "../a/b.md", "a/b.md", "z/a/b.md"))
}

func TestBind_ByName_One(t *testing.T) {
	require.Equal(t, "deep/er/b.md", bound(t, "n.md", "b", "deep/er/b.md", "deep/bb.md"))
	require.Equal(t, "deep/er/b.md", bound(t, "n.md", "er/b", "deep/er/b.md", "deep/ber/b.md"), "the folders of the target")
	require.Equal(t, "a/cat.png", bound(t, "n.md", "cat.png", "a/cat.png", "a/cat.jpg"), "an ending is part of the name")
	require.Empty(t, bound(t, "n.md", "cat.png", "cat.jpg", "cat.md"))
	require.Equal(t, "a/v1.2 notes.md", bound(t, "n.md", "v1.2 notes", "a/v1.2 notes.md"), "a dot in a name")
}

func TestBind_ByName_TheNotesFolderFirst(t *testing.T) {
	require.Equal(t, "x/y/b.md", bound(t, "x/y/n.md", "b", "b2/b.md", "x/y/b.md", "a/b.md"))
}

func TestBind_ByName_TheFewestParts(t *testing.T) {
	require.Equal(t, "z/b.md", bound(t, "x/n.md", "b", "a/a/b.md", "z/b.md"))
}

func TestBind_ByName_TheFirstByPath(t *testing.T) {
	for _, order := range [][]string{{"c/b.md", "a/b.md", "d/b.md"}, {"d/b.md", "c/b.md", "a/b.md"}} {
		require.Equal(t, "a/b.md", bound(t, "n.md", "b", order...))
	}
}

// Composed and decomposed letters are one name; the form as written is preferred.
func TestBind_AccentForms(t *testing.T) {
	composed, decomposed := "caf\u00e9", "cafe\u0301"
	require.Equal(t, "a/"+decomposed+".md", bound(t, "n.md", composed, "a/"+decomposed+".md"))
	require.Equal(t, "b/"+composed+".md", bound(t, "n.md", composed, "a/"+decomposed+".md", "b/"+composed+".md"))
	require.Equal(t, "a/"+decomposed+".md", bound(t, "n.md", decomposed, "a/"+decomposed+".md", "b/"+composed+".md"))
}

func TestBind_NoneStaysOpen(t *testing.T) {
	s, n := NewState(), fil()
	apply(t, s, note(n, "n.md", 1, "nothing", "also/nothing"))
	require.Equal(t, []string{n}, s.OpenFiles())
	require.Empty(t, s.Files[n].Refs[0].To)
	require.Equal(t, "nothing", s.Files[n].Refs[0].Name)
}

// A name that very many files have binds by a whole path only.
func TestBind_ANameOfVeryManyFiles(t *testing.T) {
	s := NewState()
	for i := range maxFit + 1 {
		apply(t, s, put(fil(), "d"+strconv.Itoa(i)+"/r.md", 1, 1))
	}
	n := fil()
	apply(t, s, note(n, "n.md", 1, "r", "d7/r"))
	require.Empty(t, s.Files[n].Refs[0].To)
	require.NotEmpty(t, s.Files[n].Refs[1].To)
}

func TestApply_BindsWhenAFileAppears(t *testing.T) {
	s, n, a, b := NewState(), fil(), fil(), fil()
	apply(t, s, note(n, "x/n.md", 1, "later"))
	apply(t, s, put(a, "far/away/later.md", 1, 1), put(b, "x/later.md", 1, 1))
	require.Equal(t, b, s.Files[n].Refs[0].To, "the best of those that came together")
	require.Empty(t, s.OpenFiles())
	require.Equal(t, []string{n}, s.Backlinks(b))
	require.Empty(t, s.Backlinks(a))
}

func TestApply_AFileRestoredAppears(t *testing.T) {
	s, n, a := NewState(), fil(), fil()
	apply(t, s, put(a, "t.md", 1, 1))
	apply(t, s, Entry{Op: OpDelete, File: a})
	apply(t, s, note(n, "n.md", 1, "t"))
	require.Empty(t, s.Files[n].Refs[0].To)
	apply(t, s, Entry{Op: OpRestore, File: a})
	require.Equal(t, a, s.Files[n].Refs[0].To)
}

// A note that moves stands in another folder: what was open there is looked at again.
func TestApply_AMovedNoteBindsFromItsNewFolder(t *testing.T) {
	s, n, a := NewState(), fil(), fil()
	apply(t, s, put(a, "x/sub/t.md", 1, 1))
	apply(t, s, note(n, "n.md", 1, "../sub/t"))
	require.Empty(t, s.Files[n].Refs[0].To)
	apply(t, s, Entry{Op: OpMove, File: n, Path: "x/y/n.md"})
	require.Equal(t, a, s.Files[n].Refs[0].To)
}

func TestApply_TheIndexesFollowTheFiles(t *testing.T) {
	s, n, m, a := NewState(), fil(), fil(), fil()
	apply(t, s, put(a, "t.md", 1, 1), note(n, "n.md", 1, "t", "gone"), note(m, "m.md", 1, "t"))
	require.ElementsMatch(t, []string{n, m}, s.Backlinks(a))
	held := s.Clone()
	apply(t, s, note(n, "n.md", 2))
	require.Equal(t, []string{m}, s.Backlinks(a))
	require.Empty(t, s.OpenFiles())
	apply(t, s, Entry{Op: OpPurge, File: m})
	require.Empty(t, s.Backlinks(a))
	require.ElementsMatch(t, []string{n, m}, held.Backlinks(a), "a copy taken before is not changed")
	require.Equal(t, []string{n}, held.OpenFiles())
}

func TestRemote(t *testing.T) {
	sp, f := ids.New("spc"), fil()
	space, file, version, ok := Remote("odin-file://" + sp + "/" + f)
	require.True(t, ok)
	require.Equal(t, []any{sp, f, 0}, []any{space, file, version})
	_, _, version, ok = Remote("odin-file://" + ids.New("usr") + "/" + f + "@12")
	require.True(t, ok)
	require.Equal(t, 12, version)
	for _, bad := range []string{f, "", "odin-file://me/" + f, "odin-file://" + sp + "/x", "odin-file://" + sp,
		"odin-file://" + sp + "/" + f + "@0", "odin-file://" + sp + "/" + f + "@", "odin-file://" + sp + "/" + f + "@-1",
		"odin-file://" + sp + "/" + f + "@01", "odin-file://" + sp + "/" + f + "/x", "file://" + sp + "/" + f} {
		_, _, _, ok := Remote(bad)
		require.False(t, ok, bad)
	}
}

// The same log gives the same bindings however it is come by: at once, or from a snapshot taken at any commit.
func TestApply_SameBindingsFromEverySnapshot(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	names := []string{"a", "b", "x/a", "y/x/a", "caf\u00e9", "cafe\u0301", "A", "p.png", "../a"}
	paths := []string{"a.md", "x/a.md", "y/x/a.md", "z/A.md", "b.md", "x/caf\u00e9.md", "y/cafe\u0301.md", "p.png", "x/p.png", "x/n.md", "y/b.md"}
	for range 200 {
		s := NewState()
		var log []Commit
		var files []string
		for range 30 {
			id := fil()
			path := paths[r.IntN(len(paths))]
			var e Entry
			switch op := r.IntN(6); {
			case op <= 2 || len(files) == 0:
				e = note(id, path, 1, names[r.IntN(len(names))], names[r.IntN(len(names))])
			default:
				id = files[r.IntN(len(files))]
				f := s.Files[id]
				switch {
				case f == nil:
					continue
				case op == 3 && f.DeletedAt == nil:
					e = note(id, f.Path, f.Newest()+1, names[r.IntN(len(names))])
				case op == 4 && f.DeletedAt == nil:
					e = Entry{Op: OpMove, File: id, Path: path}
				case op == 5 && f.DeletedAt != nil:
					e = Entry{Op: OpRestore, File: id}
				case f.DeletedAt == nil:
					e = Entry{Op: OpDelete, File: id}
				default:
					e = Entry{Op: OpPurge, File: id}
				}
			}
			c := commit(s, e)
			next := s.Clone()
			if next.Apply(c) != nil {
				continue // the path was taken
			}
			s, log = next, append(log, c)
			if s.Files[id] != nil && !slices.Contains(files, id) {
				files = append(files, id)
			}
		}
		at := r.IntN(len(log))
		from := NewState()
		for _, c := range log[:at] {
			require.NoError(t, from.Apply(c))
		}
		// What a snapshot holds: the files and the head, nothing else.
		loaded := NewState()
		loaded.Head = from.Head
		for _, f := range from.Files {
			require.NoError(t, loaded.Add(f))
		}
		for _, c := range log[at:] {
			require.NoError(t, loaded.Apply(c))
		}
		require.Equal(t, s.Files, loaded.Files)
		for id := range s.Files {
			require.ElementsMatch(t, s.Backlinks(id), loaded.Backlinks(id))
		}
		require.ElementsMatch(t, s.OpenFiles(), loaded.OpenFiles())
	}
}

// One commit cannot make every copy compare names without end: past its share, a link binds by a whole path only.
// Which links those are follows from the order of the commit, so every copy agrees.
func TestBind_OneCommitHasABound(t *testing.T) {
	s := NewState()
	for i := range maxFit {
		apply(t, s, put(fil(), "d"+strconv.Itoa(i)+"/r.md", 1, 1))
	}
	heavy := func(file, path string) Entry {
		var names []string
		for i := range maxLooks/maxFit/2 + 1 {
			names = append(names, "nowhere"+strconv.Itoa(i)+"/r")
		}
		return note(file, path, 1, names...)
	}
	a, b, c := fil(), fil(), fil()
	apply(t, s, heavy(a, "a.md"), heavy(b, "b.md"), note(c, "c.md", 1, "r", "d7/r"))
	require.Empty(t, s.Files[c].Refs[0].To)
	require.NotEmpty(t, s.Files[c].Refs[1].To)
	d := fil()
	apply(t, s, note(d, "d.md", 1, "r"))
	require.NotEmpty(t, s.Files[d].Refs[0].To, "the next commit has its own")
}

// A restore that carries what the old text says is taken at its word, also when it says nothing; one without it
// leaves the file's references as they are.
func TestApply_RestoreOfAnOlderVersion(t *testing.T) {
	s, n, a := NewState(), fil(), fil()
	apply(t, s, put(a, "a.md", 1, 1))
	apply(t, s, note(n, "n.md", 1))
	e := note(n, "n.md", 2, "a")
	e.Tags, e.Front, e.Unread = []string{"new"}, map[string]string{"k": "v"}, []string{"tags"}
	apply(t, s, e)

	apply(t, s, Entry{Op: OpRestore, File: n, Version: 1})
	require.Equal(t, []string{n}, s.Backlinks(a), "an entry that says nothing about the text changes nothing")

	apply(t, s, Entry{Op: OpRestore, File: n, Version: 1, Said: true})
	f := s.Files[n]
	require.Empty(t, f.Refs)
	require.Empty(t, f.Tags)
	require.Empty(t, f.Front)
	require.Empty(t, f.Unread)
	require.Empty(t, s.Backlinks(a))

	apply(t, s, Entry{Op: OpRestore, File: n, Version: 2, Said: true, Refs: []Ref{{How: RefLink, Name: "a"}},
		Tags: []string{"new"}})
	require.Equal(t, a, s.Files[n].Refs[0].To, "bound as for a put")
	require.Equal(t, []string{"new"}, s.Files[n].Tags)
	require.Equal(t, []string{n}, s.Backlinks(a))

	refused(t, s, Entry{Op: OpRestore, File: n, Said: true})
}

// The open links of other notes that a commit's files can fill count against the same bound, and past it only a whole
// path binds. Which links those are is fixed, so that the whole log and a snapshot with the rest give one state.
func TestBind_OtherNotesCountToo(t *testing.T) {
	var holders, first []Entry
	var ids []string
	for i := range 20 {
		id := fil()
		ids = append(ids, id)
		holders = append(holders, note(id, "n"+strconv.Itoa(i)+".md", 1, "x", "sub/x", "nothing"))
	}
	// The notes are gone over by their ids.
	slices.Sort(ids)
	var target string
	for _, p := range []string{"a/x.md", "b/x.md", "sub/x.md"} {
		id := fil()
		if p == "sub/x.md" {
			target = id
		}
		first = append(first, put(id, p, 1, 1))
	}
	log := []Commit{}
	writer := NewState()
	for _, changes := range [][]Entry{holders, first} {
		c := commit(writer, changes...)
		require.NoError(t, writer.Apply(c))
		log = append(log, c)
	}
	// replay gives the state from the log, or from a snapshot after the first commit and the rest of the log.
	replay := func(looks, walk int, snapshot bool) (*State, spent) {
		limited := func() *State {
			s := NewState()
			s.maxLooks, s.maxWalk, s.tally = looks, walk, &spent{}
			return s
		}
		s := limited()
		require.NoError(t, s.Apply(log[0]))
		if snapshot {
			loaded := limited()
			loaded.Head = s.Head
			for _, f := range s.Files {
				require.NoError(t, loaded.Add(f))
			}
			s = loaded
		}
		require.NoError(t, s.Apply(log[1]))
		return s, *s.tally
	}
	for range 100 {
		for _, snapshot := range []bool{false, true} {
			// Six comparisons a note: five notes are served by name, the others by the whole path alone.
			s, cost := replay(30, 1000, snapshot)
			require.LessOrEqual(t, cost.looks, 30)
			for i, id := range ids {
				refs := s.Files[id].Refs
				require.Equal(t, i < 5, refs[0].To != "", "note %d by name", i)
				require.Equal(t, target, refs[1].To, "note %d by its path", i)
			}
			// Seven links are gone over, and no more.
			s, cost = replay(30, 7, snapshot)
			require.LessOrEqual(t, cost.walked, 7)
			require.Equal(t, target, s.Files[ids[1]].Refs[1].To)
			require.Empty(t, s.Files[ids[3]].Refs[1].To)
		}
	}
}
