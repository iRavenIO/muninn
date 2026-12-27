// Package vec holds the collections of vectors: what the files of one are, how a segment
// is made and read, and the search. It opens no space: it is given the state of one, and the bytes of its files.
package vec

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
)

// Form is the number of the form of collection.json (forms.txt).
const Form = 1

// maxDescription is far more than collection.json ever is.
const maxDescription = 4 << 10

// Collection is the file collection.json in the folder of a collection.
type Collection struct {
	V         int    `json:"v"`
	ID        string `json:"id"`
	Dimension int    `json:"dimension"`
	Distance  string `json:"distance"`
	Embed     bool   `json:"embed"`
	// EmbedName is empty when the callers bring the vectors.
	EmbedName string `json:"embed_name"`
	MadeAt    string `json:"made_at"`
}

// New is an empty collection for vectors that the callers bring. No distance is the usual one.
func New(dimension int, distance string, at time.Time) Collection {
	if distance == "" {
		distance = domain.Distances()[0]
	}
	return Collection{V: Form, ID: ids.New(domain.CollectionPrefix), Dimension: dimension, Distance: distance,
		MadeAt: at.UTC().Format(domain.TimeForm)}
}

// Embedding is the collection when Muninn makes its vectors, by the embedding name.
func (c Collection) Embedding(name string) Collection {
	c.Embed, c.EmbedName = true, name
	return c
}

// Encode writes the file.
func (c Collection) Encode() ([]byte, error) { return json.Marshal(c) }

// Open gives the bytes of a version of a file of the collection.
type Open func(ctx context.Context, v domain.Version) (io.ReadCloser, error)

// broken is a file of a collection that is not what Muninn wrote. The log names it by its id alone.
func broken(ctx context.Context, file string) error {
	logx.Event(ctx, "muninn.collection.broken", logx.ID(file))
	return errs.New("internal_error")
}

// Describe reads what a collection is. space is the id of the space, for what is kept.
func (c *Cache) Describe(ctx context.Context, space string, f Folder, open Open) (Collection, error) {
	v := newest(f.File)
	name := space + "/" + v.Object
	if known, ok := c.get(name); ok {
		return known.(Collection), nil
	}
	body, err := open(ctx, v)
	if err != nil {
		return Collection{}, err
	}
	defer func() { _ = body.Close() }()
	b, err := io.ReadAll(io.LimitReader(body, maxDescription+1))
	if err != nil {
		return Collection{}, err
	}
	var out Collection
	if len(b) > maxDescription || domain.Strict(b, &out) != nil || out.V != Form || !ids.Valid(out.ID, domain.CollectionPrefix) ||
		out.Dimension < 1 || out.Dimension > domain.MaxDimension || !slices.Contains(domain.Distances(), out.Distance) {
		return Collection{}, broken(ctx, f.File.ID)
	}
	c.put(name, out, 300)
	return out, nil
}

// describing is how many descriptions are read at once. Each is a few hundred bytes.
const describing = 16

// Told is what is said of one folder: what the collection is, or why that is not known.
type Told struct {
	What Collection
	Err  error
}

// DescribeAll reads what each of the collections is, several at once. An error is one that ended all of it.
func (c *Cache) DescribeAll(ctx context.Context, space string, folders []Folder, open Open) ([]Told, error) {
	out := make([]Told, len(folders))
	var missing []int
	for i, f := range folders {
		if known, ok := c.get(space + "/" + newest(f.File).Object); ok {
			out[i].What = known.(Collection)
		} else {
			missing = append(missing, i)
		}
	}
	err := together(ctx, describing, missing, func(i int) string { return folders[i].File.ID }, func(ctx context.Context, i int) error {
		out[i].What, out[i].Err = c.Describe(ctx, space, folders[i], open)
		return ctx.Err()
	})
	return out, err
}

// Folder is the folder of a collection as the state of a space has it.
type Folder struct {
	Path string // of the collection, without the ending of the folder
	// File is collection.json. It is nil when the rest of the folder is what a removal left.
	File *domain.File
	// Removed says that File is in the trash: the collection is being removed, and nobody finds it any more.
	Removed  bool
	Segments []Segment // in the order of their numbers; a later one decides over an earlier one
	// Strange is what lies in the folder and Muninn never puts there. A collection with one is broken: it is only removed.
	Strange []*domain.File
}

// Segment is one file of items. Its name says how many rows it has, so that this need not be read.
type Segment struct {
	File   *domain.File
	Number uint64
	Items  int // rows with a vector, which come first
	Marks  int // rows that say that an id is gone
}

func newest(f *domain.File) domain.Version { return f.Versions[len(f.Versions)-1] }

// Size is the length of the segment's file.
func (s Segment) Size() int64 { return newest(s.File).Size }

var segmentName = regexp.MustCompile(`^seg-([0-9]{12})-(0|[1-9][0-9]{0,8})-(0|[1-9][0-9]{0,8})\.db$`)

// DescriptionPath is where the file that says what the collection at path is lies.
func DescriptionPath(path string) string {
	return path + domain.CollectionEnding + "/" + domain.CollectionFile
}

// SegmentPath is where a segment of the collection at path lies.
func SegmentPath(path string, number uint64, items, marks int) string {
	return fmt.Sprintf("%s%s/seg-%012d-%d-%d.db", path, domain.CollectionEnding, number, items, marks)
}

// Next is the number of the next segment.
func (f Folder) Next() uint64 {
	if len(f.Segments) == 0 {
		return 1
	}
	return f.Segments[len(f.Segments)-1].Number + 1
}

// Rows is how many rows all segments have.
func (f Folder) Rows() (n int) {
	for _, s := range f.Segments {
		n += s.Items + s.Marks
	}
	return n
}

// Bytes is what the collection takes in the space.
func (f Folder) Bytes() (n int64) {
	for _, file := range f.Files() {
		n += newest(file).Size
	}
	return n
}

// Files are all files of the folder, collection.json first.
func (f Folder) Files() []*domain.File {
	var out []*domain.File
	if f.File != nil {
		out = append(out, f.File)
	}
	for _, s := range f.Segments {
		out = append(out, s.File)
	}
	return append(out, f.Strange...)
}

// Live says that there is a collection here, and not what is left of one.
func (f Folder) Live() bool { return f.File != nil && !f.Removed }

// Same says whether g is the folder f with the same files in the same versions.
func (f Folder) Same(g Folder) bool {
	return f.Path == g.Path && f.Removed == g.Removed && slices.EqualFunc(f.Files(), g.Files(), func(a, b *domain.File) bool {
		return a.ID == b.ID && a.Newest() == b.Newest()
	})
}

// Folders are the collections of a space by path, those that a removal left unfinished among them, but not Muninn's own.
func Folders(st *domain.State) []Folder {
	by := map[string]*Folder{}
	for _, f := range st.Files {
		if strings.HasPrefix(f.Path, domain.Reserved) {
			continue
		}
		add(by, f)
	}
	out := make([]Folder, 0, len(by))
	for _, f := range by {
		out = append(out, *f)
	}
	slices.SortFunc(out, func(a, b Folder) int { return cmp.Compare(a.Path, b.Path) })
	for i := range out {
		out[i].sort()
	}
	return out
}

// FolderAt is the folder of the collection at path; without File when there is none.
func FolderAt(st *domain.State, path string) Folder {
	by := map[string]*Folder{path: {Path: path}}
	for _, f := range st.Files {
		if domain.CollectionOf(f.Path) == path {
			add(by, f)
		}
	}
	out := *by[path]
	out.sort()
	return out
}

func add(by map[string]*Folder, f *domain.File) {
	path := domain.CollectionOf(f.Path)
	if path == "" {
		return
	}
	in := by[path]
	if in == nil {
		in = &Folder{Path: path}
		by[path] = in
	}
	name := f.Path[strings.LastIndexByte(f.Path, '/')+1:]
	if name == domain.CollectionFile {
		if in.File == nil {
			in.File, in.Removed = f, f.DeletedAt != nil
			return
		}
		// One that is there goes before one in the trash.
		if in.Removed && f.DeletedAt == nil {
			in.File, in.Removed, f = f, false, in.File
		}
		in.Strange = append(in.Strange, f)
		return
	}
	parts := segmentName.FindStringSubmatch(name)
	if parts == nil || f.DeletedAt != nil {
		in.Strange = append(in.Strange, f)
		return
	}
	s := Segment{File: f}
	s.Number, _ = strconv.ParseUint(parts[1], 10, 64) // digits by the expression
	s.Items, _ = strconv.Atoi(parts[2])
	s.Marks, _ = strconv.Atoi(parts[3])
	in.Segments = append(in.Segments, s)
}

func (f *Folder) sort() {
	slices.SortFunc(f.Segments, func(a, b Segment) int { return cmp.Compare(a.Number, b.Number) })
	slices.SortFunc(f.Strange, func(a, b *domain.File) int { return cmp.Compare(a.ID, b.ID) })
}

// sound refuses a collection whose files do not say what is in it: one with a strange file, or with two segments of
// one number, which have no order.
func (f Folder) sound(ctx context.Context) error {
	bad := len(f.Strange) > 0
	for i := 1; i < len(f.Segments); i++ {
		bad = bad || f.Segments[i].Number == f.Segments[i-1].Number
	}
	if bad {
		return broken(ctx, f.File.ID)
	}
	return nil
}
