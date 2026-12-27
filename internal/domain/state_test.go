package domain

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

var start = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func fil() string { return ids.New(FilePrefix) }

func commit(s *State, changes ...Entry) Commit {
	return Commit{V: CommitForm, Number: s.Head + 1, At: start.Add(time.Duration(s.Head) * time.Second).Format(TimeForm),
		Author: "user", Writer: "0123456789abcdef", Changes: changes}
}

func apply(t *testing.T, s *State, changes ...Entry) {
	t.Helper()
	require.NoError(t, s.Apply(commit(s, changes...)))
}

func refused(t *testing.T, s *State, changes ...Entry) {
	t.Helper()
	require.ErrorIs(t, s.Clone().Apply(commit(s, changes...)), ErrApply)
}

func put(file, path string, version int, size int64) Entry {
	return Entry{Op: OpPut, File: file, Path: path, Kind: "blob", Version: version, Size: size, SHA256: "s",
		Object: "v/" + file + "/" + string(rune('0'+version)) + "-00000000"}
}

func TestApply_Put(t *testing.T) {
	s, f := NewState(), fil()
	apply(t, s, put(f, "A/b.md", 1, 10))
	before := s.Clone()
	apply(t, s, put(f, "A/b.md", 2, 5))
	require.Equal(t, uint64(2), s.Head)
	require.Equal(t, f, s.ByPath["a/b.md"])
	require.Equal(t, int64(15), s.Bytes, "every kept version counts")
	require.Equal(t, 2, s.Files[f].Newest())
	require.Equal(t, uint64(2), s.Files[f].Touched)
	require.Len(t, before.Files[f].Versions, 1, "a copy of the state is not changed by what is applied later")
	refused(t, s, put(f, "A/b.md", 2, 1))
	refused(t, s, put(f, "A/b.md", 4, 1))
	refused(t, s, put(f, "elsewhere", 3, 1))
	refused(t, s, put(fil(), "a/B.md", 1, 1))
	refused(t, s, put(fil(), "c", 2, 1))
	other := put(f, "A/b.md", 3, 1)
	other.Object = "v/" + fil() + "/3-00000000"
	refused(t, s, other)
	gap := commit(s, put(f, "A/b.md", 3, 1))
	gap.Number++
	require.ErrorIs(t, s.Clone().Apply(gap), ErrApply)
}

func TestApply_Move(t *testing.T) {
	s, f, g := NewState(), fil(), fil()
	apply(t, s, put(f, "a", 1, 1), put(g, "g", 1, 1))
	apply(t, s, Entry{Op: OpMove, File: f, Path: "A"})
	require.Equal(t, "A", s.Files[f].Path)
	apply(t, s, Entry{Op: OpMove, File: f, Path: "b"})
	require.Equal(t, map[string]string{"b": f, "g": g}, s.ByPath)
	refused(t, s, Entry{Op: OpMove, File: f, Path: "G"})
	refused(t, s, Entry{Op: OpMove, File: fil(), Path: "z"})
}

func TestApply_Delete(t *testing.T) {
	s, f := NewState(), fil()
	apply(t, s, put(f, "a", 1, 7))
	apply(t, s, Entry{Op: OpDelete, File: f})
	require.NotNil(t, s.Files[f].DeletedAt)
	require.Empty(t, s.ByPath)
	require.Equal(t, int64(7), s.Bytes, "the trash counts")
	refused(t, s, Entry{Op: OpDelete, File: f})
	refused(t, s, put(f, "a", 2, 1))
}

func TestApply_Restore(t *testing.T) {
	s, f := NewState(), fil()
	apply(t, s, put(f, "a", 1, 7))
	apply(t, s, put(f, "a", 2, 3))
	refused(t, s, Entry{Op: OpRestore, File: f})
	apply(t, s, Entry{Op: OpDelete, File: f})
	g := fil()
	apply(t, s, put(g, "A", 1, 1))
	refused(t, s, Entry{Op: OpRestore, File: f})
	apply(t, s, Entry{Op: OpDelete, File: g})
	apply(t, s, Entry{Op: OpRestore, File: f})
	require.Nil(t, s.Files[f].DeletedAt)
	require.Equal(t, f, s.ByPath["a"])
	apply(t, s, Entry{Op: OpRestore, File: f, Version: 1})
	v := s.Files[f].Versions
	require.Len(t, v, 3)
	require.Equal(t, 3, v[2].N)
	require.Equal(t, v[0].Object, v[2].Object)
	require.Equal(t, int64(11), s.Bytes, "an object that two versions name counts once")
	refused(t, s, Entry{Op: OpRestore, File: f, Version: 9})
}

func TestApply_Purge(t *testing.T) {
	s, f := NewState(), fil()
	apply(t, s, put(f, "a", 1, 7))
	apply(t, s, put(f, "a", 2, 3))
	apply(t, s, Entry{Op: OpPurge, File: f})
	require.Empty(t, s.Files)
	require.Empty(t, s.ByPath)
	require.Zero(t, s.Bytes)
	require.Empty(t, s.Objects())
	refused(t, s, Entry{Op: OpPurge, File: f})
}

func TestApply_Drop(t *testing.T) {
	s, f := NewState(), fil()
	apply(t, s, put(f, "a", 1, 7))
	apply(t, s, put(f, "a", 2, 3))
	apply(t, s, Entry{Op: OpRestore, File: f, Version: 1}) // version 3 is the object of version 1
	touched := s.Files[f].Touched
	apply(t, s, Entry{Op: OpDrop, File: f, Versions: []int{1, 2}})
	require.Equal(t, touched, s.Files[f].Touched)
	require.Equal(t, int64(7), s.Bytes)
	require.Equal(t, map[string]bool{s.Files[f].Versions[2].Object: true}, s.Objects(),
		"the object that the newest version names is still needed")
	refused(t, s, Entry{Op: OpDrop, File: f, Versions: []int{3}})
	refused(t, s, Entry{Op: OpDrop, File: f, Versions: []int{1}})
	refused(t, s, Entry{Op: OpRestore, File: f, Version: 2})
}

func TestApply_Template(t *testing.T) {
	s := NewState()
	id := ids.New("tpl")
	apply(t, s, Entry{Op: OpTemplate, ID: id, Version: 2})
	require.Equal(t, TemplateRef{id, 2}, s.Template)
	refused(t, s, Entry{Op: OpTemplate, ID: id})
	refused(t, s, Entry{Op: OpTemplate})
	refused(t, s, Entry{Op: "rename"})

	// The first commit, and it alone, may say that the space is made from none.
	s = NewState()
	refused(t, s, Entry{Op: OpTemplate, Version: 1})
	refused(t, s, Entry{Op: OpTemplate, ID: id})
	apply(t, s, Entry{Op: OpTemplate})
	require.Equal(t, TemplateRef{}, s.Template)
	require.EqualValues(t, 1, s.Head)
	refused(t, s, Entry{Op: OpTemplate})
}

func TestApply_BindsOpenReferences(t *testing.T) {
	s, note, a, b := NewState(), fil(), fil(), fil()
	n := put(note, "work/plan.md", 1, 1)
	n.Refs = []Ref{{How: RefLink, Name: "Other Note"}, {How: RefEmbed, Name: "img/cat.png"}, {How: RefLink, Name: "never"}}
	apply(t, s, n)
	before := s.Clone()
	// Both satisfy the name; the one in the note's own folder is nearer, although it comes second.
	apply(t, s, put(a, "deep/other note.md", 1, 1), put(b, "work/other note.md", 1, 1))
	require.Equal(t, b, s.Files[note].Refs[0].To)
	require.Empty(t, before.Files[note].Refs[0].To)
	cat := fil()
	apply(t, s, put(cat, "x.png", 1, 1))
	require.Empty(t, s.Files[note].Refs[1].To, "a target with a folder needs the folder")
	apply(t, s, Entry{Op: OpMove, File: cat, Path: "work/img/cat.png"})
	require.Equal(t, cat, s.Files[note].Refs[1].To)
	require.Empty(t, s.Files[note].Refs[2].To)
}

func TestApply_DoneIsForgottenAfterADay(t *testing.T) {
	s := NewState()
	c := commit(s, put(fil(), "a", 1, 1))
	c.Idem = &Idem{"k", "r"}
	require.NoError(t, s.Apply(c))
	later := commit(s, put(fil(), "b", 1, 1))
	later.At = start.Add(IdemLife).Format(TimeForm)
	require.NoError(t, s.Apply(later))
	require.Contains(t, s.Done, "k")
	later = commit(s, put(fil(), "c", 1, 1))
	later.At = start.Add(IdemLife + time.Second).Format(TimeForm)
	require.NoError(t, s.Apply(later))
	require.NotContains(t, s.Done, "k")
}

func TestDecodeCommit_NewerOrOtherForm_Refused(t *testing.T) {
	s := NewState()
	good, err := json.Marshal(commit(s, put(fil(), "a", 1, 1)))
	require.NoError(t, err)
	_, err = DecodeCommit(good, 1)
	require.NoError(t, err)
	with := func(k string, v any) []byte {
		m := map[string]any{}
		require.NoError(t, json.Unmarshal(good, &m))
		m[k] = v
		b, err := json.Marshal(m)
		require.NoError(t, err)
		return b
	}
	_, err = DecodeCommit(with("v", CommitForm+1), 1)
	require.ErrorIs(t, err, ErrNewerForm)
	require.True(t, errs.Is(err, "internal_error"))
	for _, b := range [][]byte{with("v", 0), with("new_field", 1), with("number", 2), with("writer", ""),
		with("changes", []any{}), with("changes", make([]Entry, MaxChanges+1)), with("at", "yesterday"),
		append(good, '{'), []byte("x")} {
		_, err = DecodeCommit(b, 1)
		require.ErrorIs(t, err, ErrBadObject, "%s", b)
	}
}

func TestCheckPath(t *testing.T) {
	long := string(make([]byte, 0, 256))
	for range 256 {
		long += "a"
	}
	five := long[:250] + "/" + long[:250] + "/" + long[:250] + "/" + long[:250] + "/" + long[:30]
	for path, reason := range map[string]string{"": "empty", "a//b": "empty", "/a": "empty", "a/": "empty",
		"a/../b": "dot_part", ".": "dot_part", "a\x00b": "control_character", "a\nb": "control_character",
		".muninn/x": "reserved", ".Muninn/x": "reserved", "a\xff": "not_utf8", long: "part_too_long", five: "too_long"} {
		var e *errs.Error
		require.ErrorAs(t, CheckPath(path, false), &e, "%q", path)
		require.Equal(t, reason, e.Details["reason"], "%q", path)
	}
	for _, path := range []string{"a", "Zürich/plan of 2026.md", ".hidden", "a/...", long[:255]} {
		require.NoError(t, CheckPath(path, false))
	}
	require.NoError(t, CheckPath(".muninn/x", true))
}
