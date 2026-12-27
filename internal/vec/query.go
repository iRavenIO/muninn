package vec

import (
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"sync"

	"github.com/iRavenIO/muninn/internal/sqlbox"
)

// Tag is one tag that an item has to have. Value is a JSON text, number, true or false.
type Tag struct {
	Key   string
	Value json.RawMessage
}

// Filter are tags that an item has to have, all of them. No tag is every item.
type Filter []Tag

// where is the filter as SQL, whose first value has the number first. Nothing of a tag is in the words. A value is
// equal only to one of its own kind, and a number to every way to write it: SQLite reads both sides in the same way.
func (f Filter) where(first int) (sql string, params []any) {
	for i, t := range f {
		key, value := "?"+strconv.Itoa(first+2*i), "?"+strconv.Itoa(first+2*i+1)
		is, param := "", "["+string(t.Value)+"]"
		switch t.Value[0] {
		case '"':
			is = "= 'text'"
		case 't', 'f':
			// The kind is the value.
			is = "= json_type(" + value + ", '$[0]')"
		default:
			is = "IN ('integer', 'real')"
		}
		sql += " AND json_type(tags, " + key + ") " + is
		sql += " AND json_extract(tags, " + key + ") = json_extract(" + value + ", '$[0]')"
		// Tags holds a key to what may stand in such a path.
		params = append(params, `$."`+t.Key+`"`, param)
	}
	return sql, params
}

// Hit is one item of an answer.
type Hit struct {
	ID       string
	Distance float64
	Text     *string
	Tags     json.RawMessage

	row int64
}

func (h *Hit) order(o *Hit) int {
	return cmp.Or(cmp.Compare(h.Distance, o.Distance), cmp.Compare(h.ID, o.ID))
}

// best keeps the k nearest. The farthest of them is on top.
type best struct {
	k    int
	hits []*Hit
}

func (b *best) Len() int           { return len(b.hits) }
func (b *best) Less(i, j int) bool { return b.hits[i].order(b.hits[j]) > 0 }
func (b *best) Swap(i, j int)      { b.hits[i], b.hits[j] = b.hits[j], b.hits[i] }
func (b *best) Push(x any)         { b.hits = append(b.hits, x.(*Hit)) }
func (b *best) Pop() any {
	last := b.hits[len(b.hits)-1]
	b.hits = b.hits[:len(b.hits)-1]
	return last
}

// takes says whether an item belongs to the nearest that are known so far.
func (b *best) takes(distance float64, id []byte) bool {
	if len(b.hits) < b.k {
		return true
	}
	top := b.hits[0]
	return distance < top.Distance || distance == top.Distance && bytes.Compare(id, []byte(top.ID)) < 0
}

func (b *best) add(h *Hit) {
	heap.Push(b, h)
	if len(b.hits) > b.k {
		heap.Pop(b)
	}
}

// AnswerNeed is the most memory that the texts and tags of a search for k items take, with a given width.
func AnswerNeed(k, width int) int64 {
	return int64(k) * int64(width+1) * (MaxText + MaxTags + 4*MaxID + 200)
}

// Nearest gives the k items that are nearest to the vector and have the tags, the nearest first; of two that are
// equally far the one whose id comes first in the order of its bytes. Every item is looked at: the answer is exact.
func (s *Set) Nearest(ctx context.Context, vector []byte, k int, filter Filter) ([]*Hit, error) {
	return s.NearestOf(ctx, vector, k, filter, nil)
}

// NearestOf is Nearest among the items whose ids keep takes; nil takes all. It is asked by several goroutines at once
// and does not keep the id.
func (s *Set) NearestOf(ctx context.Context, vector []byte, k int, filter Filter, keep func(id []byte) bool) ([]*Hit, error) {
	if err := s.Load(ctx); err != nil {
		return nil, err
	}
	v := s.view()
	where, params := filter.where(2)
	// Right after a collection took a new length, old segments may still lie there whose rows are all decided over by
	// later ones. No distance is asked of them; a row that counts and has none is a broken file.
	// Where Muninn makes the vectors, one of zeros is none: the text was not taken, and no search by meaning finds it.
	if s.What.Embed {
		where += " AND vector <> zeroblob(length(?1))"
	}
	find := sqlbox.Stmt{SQL: "SELECT rowid, id, CASE WHEN length(vector) = length(?1) THEN vec_" + s.What.Distance +
		"(vector, ?1) END FROM item WHERE vector IS NOT NULL" + where,
		Params: append([]any{vector}, params...)}
	var mu sync.Mutex
	all := &best{k: k}
	err := s.each(ctx, s.alive(v), func(ctx context.Context, i int) error {
		return s.segment(ctx, s.Folder.Segments[i], func(d *sqlbox.DB) error {
			here := &best{k: k}
			short := false
			err := d.Each(ctx, find, func(r sqlbox.Row) bool {
				row := r.Int(0)
				if !v.has(i, row) {
					return true
				}
				if r.Null(2) {
					short = true
					return false
				}
				// Zero has a sign, which means nothing here.
				if far, id := r.Float(2)+0, r.Bytes(1); here.takes(far, id) && (keep == nil || keep(id)) {
					here.add(&Hit{ID: string(id), Distance: far, row: row})
				}
				return true
			})
			if err != nil {
				return err
			}
			if short {
				return broken(ctx, s.Folder.Segments[i].File.ID)
			}
			// Only what may be in the answer is read whole.
			mu.Lock()
			for _, h := range here.hits {
				if all.takes(h.Distance, []byte(h.ID)) {
					all.add(h)
				}
			}
			mine := slices.DeleteFunc(here.hits, func(h *Hit) bool { return !slices.Contains(all.hits, h) })
			mu.Unlock()
			for _, h := range mine {
				if err := h.read(ctx, d); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(all.hits, func(a, b *Hit) int { return a.order(b) })
	return all.hits, nil
}

func (h *Hit) read(ctx context.Context, d *sqlbox.DB) error {
	found := false
	err := d.Each(ctx, sqlbox.Stmt{SQL: "SELECT text, tags FROM item WHERE rowid = ?1", Params: []any{h.row}}, func(r sqlbox.Row) bool {
		found = true
		if !r.Null(0) {
			text := string(r.Bytes(0))
			h.Text = &text
		}
		h.Tags = bytes.Clone(r.Bytes(1))
		return true
	})
	if err == nil && (!found || !json.Valid(h.Tags)) {
		return errRows
	}
	return err
}

// Matching gives the ids of the items that have the tags. They take at most what MatchingNeed says.
func (s *Set) Matching(ctx context.Context, filter Filter) ([]string, error) {
	if err := s.Load(ctx); err != nil {
		return nil, err
	}
	v := s.view()
	where, params := filter.where(1)
	find := sqlbox.Stmt{SQL: "SELECT rowid, id FROM item WHERE vector IS NOT NULL" + where, Params: params}
	var mu sync.Mutex
	var out []string
	err := s.each(ctx, s.alive(v), func(ctx context.Context, i int) error {
		return s.segment(ctx, s.Folder.Segments[i], func(d *sqlbox.DB) error {
			return d.Each(ctx, find, func(r sqlbox.Row) bool {
				if v.has(i, r.Int(0)) {
					mu.Lock()
					out = append(out, string(r.Bytes(1)))
					mu.Unlock()
				}
				return true
			})
		})
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}
