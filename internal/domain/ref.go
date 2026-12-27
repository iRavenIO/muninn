package domain

import (
	"iter"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/iRavenIO/odin/pkg/ids"
	"golang.org/x/text/unicode/norm"
)

// How a reference was made.
const (
	RefLink   = "link"
	RefEmbed  = "embed"
	RefStated = "stated"
)

// maxFit is how many files may have a name for a link by that name alone to choose among them. More is a space made
// to be slow: such a link binds by a whole path only.
const maxFit = 1000

// maxLooks is how many files the links of one commit may be compared with when they are chosen by name. Past it they
// bind by a whole path only.
const maxLooks = 1 << 20

// maxWalk is how many links of other notes one commit goes over for the files it brought. The rest stay open.
const maxWalk = 1 << 22

// spent is what binding the links of one commit has cost: files compared with a link, and links gone over.
type spent struct{ looks, walked int }

// Ref is "this file points at that file". It has To, or, while it points at nothing, the Name that was written. To is
// a file's id, or for a file of another space what Remote reads.
type Ref struct {
	How     string `json:"how"`
	To      string `json:"to,omitempty"`
	Name    string `json:"name,omitempty"`
	Heading string `json:"heading,omitempty"`
}

func (r Ref) open() bool { return r.To == "" && r.Name != "" }

// Remote reads a reference into another space: odin-file://<space>/<file id>[@<version>]; version 0 is the newest.
func Remote(to string) (space, file string, version int, ok bool) {
	rest, ok := strings.CutPrefix(to, "odin-file://")
	space, file, found := strings.Cut(rest, "/")
	if !ok || !found || !ids.Valid(space, UserPrefix) && !ids.Valid(space, SpacePrefix) {
		return "", "", 0, false
	}
	file, v, versioned := strings.Cut(file, "@")
	if versioned {
		n, err := strconv.ParseUint(v, 10, 31)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != v {
			return "", "", 0, false
		}
		version = int(n)
	}
	if !ValidFile(file) {
		return "", "", 0, false
	}
	return space, file, version, true
}

// fold is the form in which names are compared: without regard to case, or to whether a letter with a mark is written
// as one character or two.
func fold(s string) string { return strings.ToLower(norm.NFC.String(s)) }

// lastName is the key a link's target is found under: the last part of it.
func lastName(target string) string { return fold(path.Base(target)) }

// nameKeys are the keys a file is found under: the last part of its path, with and without its ending.
func nameKeys(filePath string) []string {
	base := fold(path.Base(filePath))
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == base || stem == "" {
		return []string{base}
	}
	return []string{base, stem}
}

// fit is how well a file is what a note means by a target; a lower rank is better. Among equal ranks a file whose
// name is written as the target is goes first, then the first by path.
type fit struct {
	rank    int // 0 is not at all
	folded  bool
	path    string
	fileKey string
}

func (a fit) better(b fit) bool {
	switch {
	case b.rank == 0 || a.rank != b.rank:
		return a.rank != 0 && (b.rank == 0 || a.rank < b.rank)
	case a.folded != b.folded:
		return b.folded
	}
	return a.path < b.path
}

// rank says how well the file at filePath is what the note at notePath means by target. The
// rules and their numbers are in the README of this package. When wholly is set, only the whole path counts (rules 1 and 2).
func rank(notePath, target, filePath, fileID string, wholly bool) fit {
	no := fit{}
	if Own(filePath) { // no written link means a file of Muninn's own
		return no
	}
	want, file := fold(target), fold(filePath)
	last, base := path.Base(want), path.Base(file)
	stem := strings.TrimSuffix(base, path.Ext(base))
	if base != last && stem != last {
		return no
	}
	named := want
	if path.Ext(named) == "" {
		named += ".md"
	}
	out := fit{path: filePath, fileKey: fileID}
	// The same without the folding of accents says whether the name is written as the target is.
	out.folded = !strings.Contains(strings.ToLower(filePath), strings.ToLower(path.Base(target)))
	dir := path.Dir(fold(notePath))
	switch {
	case file == named:
		out.rank = 1
	case file == path.Join(dir, named):
		out.rank = 2
	case wholly:
		return no
	default:
		whole := strings.TrimSuffix(file, path.Ext(file))
		if strings.Contains(want, "/") && !strings.HasSuffix("/"+file, "/"+want) && !strings.HasSuffix("/"+whole, "/"+want) {
			return no
		}
		if path.Dir(file) == dir {
			out.rank = 3
		} else {
			out.rank = 4 + strings.Count(file, "/")
		}
	}
	return out
}

// sets is a map of sets that copies of a State share. A set is changed in place only by the state that made it: gen
// marks that one, and any other copies the set first. (The mark is a pointer to a value that is always the same, so
// that two states that say the same still compare as equal.)
type sets map[string]idSet

type idSet struct {
	gen *byte
	ids map[string]struct{}
}

func (s sets) add(gen *byte, key, id string) {
	set := s[key]
	if _, ok := set.ids[id]; ok {
		return
	}
	if set.gen != gen {
		set = idSet{gen, maps.Clone(set.ids)}
		if set.ids == nil {
			set.ids = map[string]struct{}{}
		}
		s[key] = set
	}
	set.ids[id] = struct{}{}
}

func (s sets) remove(gen *byte, key, id string) {
	set := s[key]
	if _, ok := set.ids[id]; !ok {
		return
	}
	if set.gen != gen {
		set = idSet{gen, maps.Clone(set.ids)}
		s[key] = set
	}
	delete(set.ids, id)
	if len(set.ids) == 0 {
		delete(s, key)
	}
}

// index takes the file as it was out of the indexes and puts it in as it is; either may be nil.
func (s *State) index(old, f *File) {
	each := func(f *File, names, wanted, back func(gen *byte, key, id string)) {
		if f == nil {
			return
		}
		if f.DeletedAt == nil && !Own(f.Path) {
			for _, k := range nameKeys(f.Path) {
				names(s.gen, k, f.ID)
			}
		}
		for _, r := range f.Refs {
			switch {
			case r.open():
				wanted(s.gen, lastName(r.Name), f.ID)
			case ValidFile(r.To):
				back(s.gen, r.To, f.ID)
			}
		}
	}
	each(old, s.names.remove, s.wanted.remove, s.back.remove)
	each(f, s.names.add, s.wanted.add, s.back.add)
}

// Backlinks are the files whose references point at id, a file of this space, in no order.
func (s *State) Backlinks(id string) []string { return slices.Collect(maps.Keys(s.back[id].ids)) }

// Targets are the ids of this space that references point at, in no order; a file that is gone for good may be
// among them.
func (s *State) Targets() []string { return slices.Collect(maps.Keys(s.back)) }

// OpenFiles are the files with a reference that points at nothing, in no order.
func (s *State) OpenFiles() []string { return slices.Collect(maps.Keys(s.open)) }

// whole gives the file that rules 1 and 2 allow a note's link, or nothing: two paths that are looked up, not
// searched. A file that may is asked whether it counts.
func (s *State) whole(notePath, target string, may func(id string) bool) fit {
	named := target
	if path.Ext(named) == "" {
		named += ".md"
	}
	var found fit
	for _, p := range []string{named, path.Join(path.Dir(notePath), named)} {
		if id, ok := s.ByPath[strings.ToLower(p)]; ok && may(id) {
			if got := rank(notePath, target, s.Files[id].Path, id, true); got.better(found) {
				found = got
			}
		}
	}
	return found
}

// among gives the best of these files for a note's link. When that would take the commit past its bound, only a
// whole path counts, and among says so by looking only at those paths.
func (s *State) among(notePath, target string, ids iter.Seq[string], count int, may func(string) bool, cost *spent) fit {
	if cost.looks+count > s.maxLooks {
		return s.whole(notePath, target, may)
	}
	cost.looks += count
	var found fit
	for id := range ids {
		if got := rank(notePath, target, s.Files[id].Path, id, false); got.better(found) {
			found = got
		}
	}
	return found
}

// best gives the file of the whole space that a note's link means, or "".
func (s *State) best(notePath, target string, cost *spent) string {
	holders := s.names[lastName(target)].ids
	every := func(string) bool { return true }
	if len(holders) > maxFit {
		return s.whole(notePath, target, every).fileKey
	}
	return s.among(notePath, target, maps.Keys(holders), len(holders), every, cost).fileKey
}

// bind fills the open references that a commit can fill. changed are the files it put, moved or restored: their own
// links are looked at against the whole space, and then the open links of every other file against them. Every copy
// does the same from the same log, also where a bound stops it: what is counted is gone over in the order of the
// commit, and the other files by their ids.
func (s *State) bind(changed []string) {
	var cost spent
	// own are the changed files with an open link, in the order of the commit.
	var order []string
	own := map[string]bool{}
	for _, id := range changed {
		if s.Files[id] != nil && s.open[id] && !own[id] {
			own[id], order = true, append(order, id)
		}
	}
	for _, id := range order {
		f := s.Files[id]
		found := map[string]string{}
		s.fill(f, func(_ int, r Ref) string {
			to, ok := found[r.Name]
			if !ok {
				to = s.best(f.Path, r.Name, &cost)
				found[r.Name] = to
			}
			return to
		})
	}
	s.bindOthers(changed, own, &cost)
	if s.tally != nil {
		*s.tally = cost
	}
}

// bindOthers fills the open links of the files the commit did not change with the files that it brought.
func (s *State) bindOthers(changed []string, own map[string]bool, cost *spent) {
	arrived := map[string][]string{} // the keys of a name to the files that came and have it
	came, seen := map[string]bool{}, map[string]bool{}
	var others []string // the files that ask for one of those names
	for _, a := range changed {
		f := s.Files[a]
		if f == nil || f.DeletedAt != nil || Own(f.Path) || came[a] {
			continue
		}
		came[a] = true
		var more []string
		for _, key := range nameKeys(f.Path) {
			if arrived[key] == nil {
				for id := range s.wanted[key].ids {
					if !own[id] && !seen[id] {
						seen[id], more = true, append(more, id)
					}
				}
			}
			arrived[key] = append(arrived[key], a)
		}
		slices.Sort(more)
		others = append(others, more...)
	}
	may := func(id string) bool { return came[id] }
	for _, id := range others {
		f := s.Files[id]
		found := map[int]string{}
		for i, r := range f.Refs {
			if cost.walked >= s.maxWalk {
				break
			}
			cost.walked++
			if !r.open() {
				continue
			}
			if files := arrived[lastName(r.Name)]; len(files) > 0 {
				found[i] = s.among(f.Path, r.Name, slices.Values(files), len(files), may, cost).fileKey
			}
		}
		s.fill(f, func(i int, _ Ref) string { return found[i] })
		if cost.walked >= s.maxWalk {
			return
		}
	}
}

// fill gives each open reference of f the file that to names, if it names one.
func (s *State) fill(f *File, to func(int, Ref) string) {
	var refs []Ref
	for i, r := range f.Refs {
		if !r.open() {
			continue
		}
		if id := to(i, r); id != "" {
			if refs == nil {
				refs = slices.Clone(f.Refs)
			}
			refs[i].To = id
		}
	}
	if refs != nil {
		c := *f
		c.Refs = refs
		s.put(&c)
	}
}
