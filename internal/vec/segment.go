package vec

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"sync"

	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

// The bounds of one item.
const (
	MaxID   = 128     // characters
	MaxText = 8 << 10 // bytes
	MaxTags = 4 << 10 // bytes of the tags as JSON
)

// Item is one item as it is stored. Vector is what sqlbox.Vector gives, Tags a JSON object, and Text is nil for none.
type Item struct {
	ID     string
	Vector []byte
	Text   *string
	Tags   string
}

const (
	createItem = `CREATE TABLE item (id TEXT PRIMARY KEY, vector BLOB, text TEXT, tags TEXT NOT NULL DEFAULT '{}', gone INTEGER NOT NULL DEFAULT 0)`
	insertItem = `INSERT INTO item (id, vector, text, tags, gone) VALUES (?1, ?2, ?3, ?4, ?5)`
)

// Most is the most bytes that the file of a segment takes, with this many items whose ids, vectors, texts and tags are
// bytes long together, and this many marks with ids of idBytes. SQLite keeps an id twice, in the row and in the index,
// and may leave pages half empty.
func Most(items int, bytes int64, marks int, idBytes int64) int64 {
	return 64<<10 + int64(items)*(10<<10+160) + bytes + bytes/500 + 6*idBytes + 180*int64(marks)
}

// Build makes the file of a segment: the items, and a mark for each id that is gone. Who gets the file closes it.
func Build(ctx context.Context, items []Item, gone []string) (*sqlbox.File, error) {
	var size, ids int64
	for _, it := range items {
		size += int64(len(it.ID) + len(it.Vector) + len(it.Tags))
		if it.Text != nil {
			size += int64(len(*it.Text))
		}
	}
	for _, id := range gone {
		ids += int64(len(id))
	}
	f := sqlbox.New()
	err := func() error {
		d, err := sqlbox.OpenFill(ctx, f, Most(len(items), size, len(gone), ids))
		if err != nil {
			return err
		}
		defer d.Close()
		return d.Fill(ctx, createItem, insertItem, func(yield func([]any) bool) {
			for _, it := range items {
				var text any
				if it.Text != nil {
					text = *it.Text
				}
				if !yield([]any{it.ID, it.Vector, text, it.Tags, int64(0)}) {
					return
				}
			}
			for _, id := range gone {
				if !yield([]any{id, nil, nil, "{}", int64(1)}) {
					return
				}
			}
		})
	}()
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// hash stands for an id where many are kept.
type hash [16]byte

func hashOf(id []byte) hash {
	sum := sha256.Sum256(id)
	return hash(sum[:16])
}

// Set is a collection as one state of the space has it, to be read. Several goroutines do not use one at once.
type Set struct {
	Folder Folder
	What   Collection
	Space  string // the id of the space, for what is kept
	Cache  *Cache
	Open   Open
	// Width is how many segments may lie in memory at once; Memory says what that takes.
	Width int
	// Loaded is called when a segment lies in memory. It may be nil.
	Loaded func()

	lists []*names // of each segment, nil as long as it is not known
}

// names are the ids of a segment in the order of its rows.
type names struct {
	hashes []hash
	bytes  int64 // of the ids themselves
}

// Memory is the most that a search takes with the given width: that many of the largest segments, and what is known
// of every row.
func (s *Set) Memory(width int) int64 {
	return s.memory(width, func(int) bool { return true })
}

// LoadNeed is the most that Load takes: only what is not known yet is read.
func (s *Set) LoadNeed() int64 {
	return s.memory(s.Width, func(i int) bool { return s.lists[i] == nil })
}

// MatchingNeed is the most that the ids of all items take, once they are loaded, with those that are no more; and how
// long these ids are together.
func (s *Set) MatchingNeed() (need, ids int64) {
	for _, l := range s.lists {
		ids += l.bytes
	}
	return ids + int64(s.Folder.Rows())*48, ids
}

func (s *Set) memory(width int, which func(int) bool) int64 {
	var sizes []int64
	for i, g := range s.Folder.Segments {
		if which(i) {
			sizes = append(sizes, sqlbox.ScanNeed(g.Size()))
		}
	}
	slices.Sort(sizes)
	var n int64
	for i := max(0, len(sizes)-width); i < len(sizes); i++ {
		n += sizes[i]
	}
	return n + int64(s.Folder.Rows())*rowBytes
}

// rowBytes is what is known of a row while a collection is read: its hash, twice at most, one of them in a map.
const rowBytes = 100

// WidthWithin is the largest width that needs at most most bytes, from 1 to at most atOnce.
func (s *Set) WidthWithin(most int64) int {
	w := 1
	for w < atOnce && w < len(s.Folder.Segments) && s.Memory(w+1) <= most {
		w++
	}
	return w
}

// atOnce is the most segments that one request reads at once.
const atOnce = 8

// segment loads one segment, gives its connection to f, and leaves nothing of it.
func (s *Set) segment(ctx context.Context, g Segment, f func(*sqlbox.DB) error) error {
	err := func() error {
		body, err := s.Open(ctx, newest(g.File))
		if err != nil {
			return err
		}
		file, err := sqlbox.Load(body, g.Size())
		_ = body.Close()
		if err != nil {
			return err
		}
		defer file.Close()
		if s.Loaded != nil {
			s.Loaded()
		}
		d, err := sqlbox.OpenScan(ctx, file)
		if err != nil {
			return err
		}
		defer d.Close()
		return f(d)
	}()
	// These statements are Muninn's own, so what they are refused for is the file.
	if errs.Is(err, "sql_refused") || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, errRows) {
		return broken(ctx, g.File.ID)
	}
	return err
}

// errRows is a segment whose rows are not those that its name tells.
var errRows = errors.New("vec: other rows than the name says")

// each runs f for these segments, Width at a time. It returns when all of them have ended, with the first error.
func (s *Set) each(ctx context.Context, segments []int, f func(ctx context.Context, i int) error) error {
	return together(ctx, s.Width, segments, func(int) string { return s.Folder.File.ID }, f)
}

// together runs f for each of the numbers, width at a time. It returns when all have ended, with the first error, which
// ends the others. file names what a number is about, should f panic.
func together(ctx context.Context, width int, numbers []int, file func(int) string, f func(ctx context.Context, i int) error) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var (
		all   sync.WaitGroup
		once  sync.Once
		first error
		next  = make(chan int, len(numbers))
	)
	for _, i := range numbers {
		next <- i
	}
	close(next)
	fail := func(err error) {
		once.Do(func() { first = err })
		stop()
	}
	one := func(i int) (err error) {
		defer func() {
			// A panic here would end the process, and what it says can hold content.
			if recover() != nil {
				logx.Event(ctx, "muninn.collection.fault", logx.ID(file(i)))
				err = errs.New("internal_error")
			}
		}()
		return f(ctx, i)
	}
	for range min(max(width, 1), len(numbers)) {
		all.Go(func() {
			for i := range next {
				if ctx.Err() != nil {
					fail(ctx.Err())
					return
				}
				if err := one(i); err != nil {
					fail(err)
					return
				}
			}
		})
	}
	all.Wait()
	return first
}

// Load learns the ids of every segment, from what is kept or from the segment itself. Everything else needs it first.
func (s *Set) Load(ctx context.Context) error {
	var missing []int
	for i := range s.lists {
		if s.lists[i] == nil {
			missing = append(missing, i)
		}
	}
	return s.each(ctx, missing, func(ctx context.Context, i int) error {
		g := s.Folder.Segments[i]
		return s.segment(ctx, g, func(d *sqlbox.DB) error {
			// The file is there, so its rows take no more than it does, whatever its name says.
			list := &names{hashes: make([]hash, 0, min(int64(g.Items+g.Marks), g.Size()/8))}
			right := true
			err := d.Each(ctx, sqlbox.Stmt{SQL: "SELECT rowid, id, vector IS NULL FROM item ORDER BY rowid"}, func(r sqlbox.Row) bool {
				n := len(list.hashes)
				right = n < g.Items+g.Marks && r.Int(0) == int64(n+1) && (r.Int(2) == 1) == (n >= g.Items)
				if right {
					id := r.Bytes(1)
					list.hashes, list.bytes = append(list.hashes, hashOf(id)), list.bytes+int64(len(id))
				}
				return right
			})
			if err != nil {
				return err
			}
			if !right || len(list.hashes) != g.Items+g.Marks {
				return errRows
			}
			s.lists[i] = list
			s.Cache.put(s.name(g), list, int64(len(list.hashes)*len(hash{})))
			return nil
		})
	})
}

func (s *Set) name(g Segment) string { return s.Space + "/" + newest(g.File).Object }

// view says which rows are items that are still there.
type view struct {
	count int
	live  [][]uint64 // of each segment a bit for each of its items, or nil when none is there
}

func (v *view) has(segment int, row int64) bool {
	bits := v.live[segment]
	return row >= 1 && (row-1)/64 < int64(len(bits)) && bits[(row-1)/64]&(1<<((row-1)%64)) != 0
}

// view goes from the newest segment to the oldest: the first word on an id counts.
func (s *Set) view() *view {
	// A segment is never written again, so the names of its objects say all of it.
	sum := sha256.New()
	for _, g := range s.Folder.Segments {
		_, _ = io.WriteString(sum, newest(g.File).Object+"\n")
	}
	name := s.Space + "/view/" + string(sum.Sum(nil))
	if known, ok := s.Cache.get(name); ok {
		return known.(*view)
	}
	out := &view{live: make([][]uint64, len(s.lists))}
	seen := make(map[hash]struct{}, s.Folder.Rows())
	cost := int64(24 * len(s.lists))
	for i := len(s.lists) - 1; i >= 0; i-- {
		items := s.Folder.Segments[i].Items
		bits, any := make([]uint64, (items+63)/64), false
		for row, h := range s.lists[i].hashes {
			if _, ok := seen[h]; ok {
				continue
			}
			seen[h] = struct{}{}
			if row < items {
				bits[row/64] |= 1 << (row % 64)
				any = true
				out.count++
			}
		}
		if any {
			out.live[i] = bits
			cost += int64(8 * len(bits))
		}
	}
	s.Cache.put(name, out, cost)
	return out
}

// Count is how many items there are.
func (s *Set) Count() int { return s.view().count }

// There says of each id whether there is an item of that name.
func (s *Set) There(ids []string) []bool {
	where := make(map[hash]int, len(ids))
	for i, id := range ids {
		where[hashOf([]byte(id))] = i
	}
	out := make([]bool, len(ids))
	for i := len(s.lists) - 1; i >= 0 && len(where) > 0; i-- {
		for row, h := range s.lists[i].hashes {
			if at, ok := where[h]; ok {
				out[at] = row < s.Folder.Segments[i].Items
				delete(where, h)
			}
		}
	}
	return out
}

// alive are the segments that have an item that is still there.
func (s *Set) alive(v *view) []int {
	var out []int
	for i := range v.live {
		if v.live[i] != nil {
			out = append(out, i)
		}
	}
	return out
}

// Ready gives the set of the collection in f, for a state of the space with the given id.
func (c *Cache) Ready(ctx context.Context, space string, f Folder, open Open) (*Set, error) {
	if f.File == nil {
		return nil, errs.New("file_not_found")
	}
	what, err := c.Describe(ctx, space, f, open)
	if err != nil {
		return nil, err
	}
	if err := f.sound(ctx); err != nil {
		return nil, err
	}
	s := &Set{Folder: f, What: what, Space: space, Cache: c, Open: open, Width: 1, lists: make([]*names, len(f.Segments))}
	for i, g := range f.Segments {
		if known, ok := c.get(s.name(g)); ok {
			s.lists[i] = known.(*names)
		}
	}
	return s, nil
}

// Path is where the segment goes that is written next, or after next others of the same commit, with this many items
// and marks.
func (s *Set) Path(next, items, marks int) string {
	return SegmentPath(s.Folder.Path, s.Folder.Next()+uint64(next), items, marks)
}

// Split shares ids that are gone out among segments, none of them larger than most bytes. A single id always gets one.
func Split(gone []string, most int64) [][]string {
	var out [][]string
	from, bytes := 0, int64(0)
	for i, id := range gone {
		if i > from && Most(0, 0, i-from+1, bytes+int64(len(id))) > most {
			out = append(out, gone[from:i])
			from, bytes = i, 0
		}
		bytes += int64(len(id))
	}
	if from < len(gone) {
		out = append(out, gone[from:])
	}
	return out
}
