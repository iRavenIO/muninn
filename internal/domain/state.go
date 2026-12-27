package domain

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

// IdemLife is how long the state remembers the commit of an idempotency key.
const IdemLife = 24 * time.Hour

// State is what the commits of a space add up to. Apply is the only way it changes. A *File in it is never changed
// after it was put there, so that copies of a State can share it.
type State struct {
	Head uint64
	// Writer is the writer of the commit Head.
	Writer   string
	Files    map[string]*File  // by file id
	ByPath   map[string]string // lower-cased path to file id, for files not deleted
	Template TemplateRef
	Bytes    int64 // every kept object once, the trash included
	Done     map[string]Done
	open     map[string]bool // files with a reference that points at nothing
	// What makes binding and the questions about references cost by what they find, not by the files there are.
	names  sets // the keys of a name to the files that are not deleted and have it
	wanted sets // the keys of a name to the files with an open reference that asks for it
	back   sets // a file's id to the files that point at it
	gen    *byte
	// The bounds of one commit's binding, which a test makes small; tally, when a test sets it, is told the cost.
	maxLooks, maxWalk int
	tally             *spent
}

// File is one file of a space.
type File struct {
	ID        string     `json:"id"`
	Path      string     `json:"path"`
	Kind      string     `json:"kind"`
	MediaType string     `json:"media_type,omitempty"`
	Versions  []Version  `json:"versions"` // ascending; the newest is the last
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	// Touched is the number of the last commit that changed the file. Removing old versions does not count.
	Touched uint64            `json:"touched"`
	Refs    []Ref             `json:"refs,omitempty"` // of the newest version
	Tags    []string          `json:"tags,omitempty"`
	Front   map[string]string `json:"front,omitempty"`
	// Unread names what of the newest version was past a bound and was not read.
	Unread []string `json:"unread,omitempty"`
}

// Newest is the number of the file's newest version.
func (f *File) Newest() int { return f.Versions[len(f.Versions)-1].N }

// Has says whether the version n of the file is kept.
func (f *File) Has(n int) bool {
	return slices.ContainsFunc(f.Versions, func(v Version) bool { return v.N == n && !v.Removed })
}

// Version is one stored state of a file.
type Version struct {
	N       int       `json:"n"`
	Object  string    `json:"object"`
	Size    int64     `json:"size"`
	SHA256  string    `json:"sha256"`
	At      time.Time `json:"at"`
	Author  string    `json:"author"`
	Commit  uint64    `json:"commit"`
	Removed bool      `json:"removed,omitempty"`
}

// TemplateRef is the template version a space has reached; the zero value is none.
type TemplateRef struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
}

// Result is what a commit did to one file: the newest version it has after it.
type Result struct {
	File    string `json:"file,omitempty"`
	Version int    `json:"version,omitempty"`
}

// Done is the commit that an idempotency key made.
type Done struct {
	Key     string    `json:"key"`
	Request string    `json:"request"`
	Commit  uint64    `json:"commit"`
	At      time.Time `json:"at"`
	Results []Result  `json:"results"`
}

// NewState is the state of a space without a commit.
func NewState() *State {
	return &State{Files: map[string]*File{}, ByPath: map[string]string{}, Done: map[string]Done{}, open: map[string]bool{},
		names: sets{}, wanted: sets{}, back: sets{}, gen: new(byte),
		maxLooks: maxLooks, maxWalk: maxWalk}
}

// At gives the file that is at the path as written, or nil.
func (s *State) At(path string) *File {
	if f := s.Files[s.ByPath[strings.ToLower(path)]]; f != nil && f.Path == path {
		return f
	}
	return nil
}

// Clone gives a State that Apply can change without changing s.
func (s *State) Clone() *State {
	c := *s
	c.Files, c.ByPath, c.Done, c.open = maps.Clone(s.Files), maps.Clone(s.ByPath), maps.Clone(s.Done), maps.Clone(s.open)
	c.names, c.wanted, c.back, c.gen = maps.Clone(s.names), maps.Clone(s.wanted), maps.Clone(s.back), new(byte)
	return &c
}

// ErrApply is a commit that does not follow from the state before it.
var ErrApply = errors.New("domain: the commit does not follow from the state")

// put stores a file and keeps the indexes and the set of files with open references.
func (s *State) put(f *File) {
	s.index(s.Files[f.ID], f)
	s.Files[f.ID] = f
	if slices.ContainsFunc(f.Refs, Ref.open) {
		s.open[f.ID] = true
	} else {
		delete(s.open, f.ID)
	}
}

// Add puts a file that was read from a snapshot into the state.
func (s *State) Add(f *File) error {
	if !ValidFile(f.ID) || s.Files[f.ID] != nil || len(f.Versions) == 0 {
		return bad{ErrBadObject}
	}
	if f.DeletedAt == nil {
		key := strings.ToLower(f.Path)
		if _, ok := s.ByPath[key]; ok {
			return bad{ErrBadObject}
		}
		s.ByPath[key] = f.ID
	}
	s.Bytes += f.counted()
	s.put(f)
	return nil
}

// counted is what the file adds to the bytes of its space: nothing if it is one of Muninn's own, which nobody wrote and
// nobody can delete.
func (f *File) counted() int64 {
	if Own(f.Path) {
		return 0
	}
	return f.bytes()
}

// Counted is the number of files that count toward the limit of a space: all but Muninn's own, the trash included.
func (s *State) Counted() (n int) {
	for _, f := range s.Files {
		if !Own(f.Path) {
			n++
		}
	}
	return n
}

// bytes counts every object of the file that is kept, once: a restored version names an object again.
func (f *File) bytes() (n int64) {
	seen := map[string]bool{}
	for _, v := range f.Versions {
		if !v.Removed && !seen[v.Object] {
			seen[v.Object], n = true, n+v.Size
		}
	}
	return n
}

// Objects are the names of the objects that a version of the state still needs.
func (s *State) Objects() map[string]bool {
	out := map[string]bool{}
	for _, f := range s.Files {
		for _, v := range f.Versions {
			if !v.Removed {
				out[v.Object] = true
			}
		}
	}
	return out
}

// Try applies one change of the commit that would be next, so that a writer can check the changes of a commit one
// after the other. The State is a Clone that is thrown away.
func (s *State) Try(author string, e Entry, at time.Time) error {
	return s.change(Commit{Number: s.Head + 1, Author: author}, e, at)
}

// Apply adds the next commit. It reads nothing but the state and the commit. After an error the State is half
// changed and is thrown away: a caller applies to a Clone.
func (s *State) Apply(c Commit) error {
	at, err := time.Parse(TimeForm, c.At)
	if err != nil || c.Number != s.Head+1 || len(c.Changes) == 0 || len(c.Changes) > c.most() {
		return bad{ErrApply}
	}
	// A copy may have been taken since the last commit: what it shares is copied before it is changed.
	s.gen = new(byte)
	var changed []string
	var results []Result
	for _, e := range c.Changes {
		if err := s.change(c, e, at); err != nil {
			return err
		}
		if e.Op == OpPut || e.Op == OpMove || e.Op == OpRestore {
			changed = append(changed, e.File)
		}
		r := Result{File: e.File}
		if f := s.Files[e.File]; f != nil {
			r.Version = f.Newest()
		}
		results = append(results, r)
	}
	s.bind(changed)
	s.Head, s.Writer = c.Number, c.Writer
	for k, d := range s.Done {
		if at.Sub(d.At) > IdemLife {
			delete(s.Done, k)
		}
	}
	if c.Idem != nil {
		s.Done[c.Idem.Key] = Done{c.Idem.Key, c.Idem.Request, c.Number, at, results}
	}
	return nil
}

func (s *State) change(c Commit, e Entry, at time.Time) error {
	no := bad{ErrApply}
	if e.Op == OpTemplate {
		if e.ID == "" && e.Version == 0 && s.Head == 0 {
			return nil // begun from a template, and made from none
		}
		if e.ID == "" || e.Version < 1 {
			return no
		}
		s.Template = TemplateRef{e.ID, e.Version}
		return nil
	}
	if !ValidFile(e.File) {
		return no
	}
	old := s.Files[e.File]
	var f File
	if old != nil {
		f = *old
		f.Versions = slices.Clone(old.Versions)
	}
	live := old != nil && old.DeletedAt == nil
	// claim takes a path for the file; another file that is not deleted may not have it.
	claim := func(p string) bool {
		key := strings.ToLower(p)
		if holder, ok := s.ByPath[key]; p == "" || (ok && holder != e.File) {
			return false
		}
		if live {
			delete(s.ByPath, strings.ToLower(old.Path))
		}
		s.ByPath[key] = e.File
		return true
	}
	version := func(object string, size int64, sum string) {
		f.Versions = append(f.Versions, Version{N: e.Version, Object: object, Size: size, SHA256: sum, At: at,
			Author: c.Author, Commit: c.Number})
	}
	switch e.Op {
	case OpPut:
		if !objectOf(e.Object, e.File) || e.Size < 0 {
			return no
		}
		if old == nil {
			if e.Version != 1 || !claim(e.Path) {
				return no
			}
			f = File{ID: e.File, Path: e.Path}
		} else if !live || e.Version != old.Newest()+1 || e.Path != old.Path {
			return no
		}
		f.Kind, f.MediaType = e.Kind, e.MediaType
		f.Refs, f.Tags, f.Front, f.Unread = nil, nil, nil, slices.Clone(e.Unread)
		if len(e.Refs) > 0 {
			f.Refs = slices.Clone(e.Refs)
		}
		if len(e.Tags) > 0 {
			f.Tags = slices.Clone(e.Tags)
		}
		if len(e.Front) > 0 {
			f.Front = maps.Clone(e.Front)
		}
		version(e.Object, e.Size, e.SHA256)
	case OpMove:
		if !live || !claim(e.Path) {
			return no
		}
		f.Path = e.Path
	case OpDelete:
		if !live {
			return no
		}
		delete(s.ByPath, strings.ToLower(f.Path))
		f.DeletedAt = &at
	case OpRestore:
		if old == nil || (e.Version == 0 && live) || (!live && !claim(f.Path)) {
			return no
		}
		f.DeletedAt = nil
		// What the restored text of a note says, as the writer read it; without it the references stay.
		if e.Said {
			if e.Version == 0 {
				return no
			}
			f.Refs, f.Tags, f.Front, f.Unread = slices.Clone(e.Refs), slices.Clone(e.Tags), maps.Clone(e.Front), slices.Clone(e.Unread)
		}
		if e.Version != 0 {
			// The commit names the old version; the new one is the next number and names the same object.
			i := slices.IndexFunc(f.Versions, func(v Version) bool { return v.N == e.Version && !v.Removed })
			if i < 0 {
				return no
			}
			v := f.Versions[i]
			f.Versions = append(f.Versions, Version{N: old.Newest() + 1, Object: v.Object, Size: v.Size, SHA256: v.SHA256,
				At: at, Author: c.Author, Commit: c.Number})
		}
	case OpPurge:
		if old == nil {
			return no
		}
		if live {
			delete(s.ByPath, strings.ToLower(old.Path))
		}
		s.Bytes -= old.counted()
		s.index(old, nil)
		delete(s.Files, e.File)
		delete(s.open, e.File)
		return nil
	case OpDrop:
		if old == nil || len(e.Versions) == 0 {
			return no
		}
		for _, n := range e.Versions {
			i := slices.IndexFunc(f.Versions, func(v Version) bool { return v.N == n })
			// The newest version is the file and is never dropped.
			if i < 0 || i == len(f.Versions)-1 || f.Versions[i].Removed {
				return no
			}
			f.Versions[i].Removed = true
		}
	default:
		return no
	}
	if e.Op != OpDrop {
		f.Touched = c.Number
	}
	if old != nil {
		s.Bytes -= old.counted()
	}
	s.Bytes += f.counted()
	s.put(&f)
	return nil
}
