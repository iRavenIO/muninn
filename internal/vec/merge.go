package vec

import (
	"context"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/sqlbox"
)

const (
	// manySmall is how many small segments a collection may have before some are merged.
	manySmall = 8
	// atLeast is how many segments a merge takes if it can: with fewer there would be a merge for every upload.
	atLeast = 4
	// mostMerged is how many it takes at most: one commit removes them and puts the new one.
	mostMerged = domain.MaxChanges - 1
	// ahead is how many rows wait between the reading and the writing.
	ahead = 16
)

// Bounds are what one merge keeps to: the rows and the bytes that it may put into one segment.
type Bounds struct {
	Rows  int
	Bytes int64
}

// Window is the segments from From to To, both with it, by their place in Folder.Segments. Only neighbours are merged,
// because the order of the segments says which word on an id counts.
type Window struct{ From, To int }

// Merged is one segment that takes the place of a window. File is nil when nothing of the window is needed any more.
// Who gets the file closes it.
type Merged struct {
	File         *sqlbox.File
	Path         string
	Items, Marks int
	// Dropped is how many rows were not taken over.
	Dropped int
	// Replaced are the files of the window.
	Replaced []*domain.File
}

// Crowded gives the window to merge next when the collection has too many small segments. The names of the files say
// all that it needs. A small segment has less than half of the rows and of the bytes that one may have: long vectors
// fill it before it has the rows, and one that is full and counted as small would have every upload merged at once.
//
// Of the windows that fit, the one that takes away the most segments for a row that is written again is the best. So
// segments of about one size are merged with each other, and a row is not written again with every upload.
func (f Folder) Crowded(b Bounds) (Window, bool) {
	small := 0
	for _, g := range f.Segments {
		if g.Items+g.Marks < (b.Rows+1)/2 && g.Size() < (b.Bytes+1)/2 {
			small++
		}
	}
	if small <= manySmall {
		return Window{}, false
	}
	for _, least := range []int{atLeast, 2} {
		if w, ok := f.best(b, least); ok {
			return w, true
		}
	}
	return Window{}, false
}

func (f Folder) best(b Bounds, least int) (best Window, found bool) {
	bestLess, bestRows := 0, 1
	for from := range f.Segments {
		rows, bytes := 0, int64(0)
		for to := from; to < len(f.Segments) && to-from < mostMerged; to++ {
			g := f.Segments[to]
			rows, bytes = rows+g.Items+g.Marks, bytes+g.Size()
			if rows > b.Rows || bytes > b.Bytes {
				break
			}
			less, cost := to-from, max(rows, 1)
			if less+1 < least {
				continue
			}
			if now, was := less*bestRows, bestLess*cost; now > was || now == was && less > bestLess {
				best, found, bestLess, bestRows = Window{from, to}, true, less, cost
			}
		}
	}
	return best, found
}

// last says of each id which segment has the last word on it.
func (s *Set) last() map[hash]int {
	out := make(map[hash]int, s.Folder.Rows())
	for i, l := range s.lists {
		for _, h := range l.hashes {
			out[h] = i
		}
	}
	return out
}

// hiding are the marks that have the last word on an id and hide an item of it that is in a segment before the one
// with the number before. The other marks say nothing that is not so without them.
func (s *Set) hiding(last map[hash]int, before int) map[hash]bool {
	out := map[hash]bool{}
	for i, l := range s.lists {
		for _, h := range l.hashes[s.Folder.Segments[i].Items:] {
			if last[h] == i {
				out[h] = false
			}
		}
	}
	for i, l := range s.lists[:before] {
		for _, h := range l.hashes[:s.Folder.Segments[i].Items] {
			if _, ok := out[h]; ok {
				out[h] = true
			}
		}
	}
	return out
}

// Dead is how many rows nobody needs, and the segment that has the most of them. Load comes before.
func (s *Set) Dead() (rows int, worst Window) {
	last := s.last()
	hiding := s.hiding(last, len(s.lists))
	most := 0
	for i, l := range s.lists {
		dead := 0
		for row, h := range l.hashes {
			if last[h] != i || row >= s.Folder.Segments[i].Items && !hiding[h] {
				dead++
			}
		}
		if rows += dead; dead > most {
			most, worst = dead, Window{i, i}
		}
	}
	return rows, worst
}

func (s *Set) window(w Window) []Segment { return s.Folder.Segments[w.From : w.To+1] }

// grown is the most bytes that the new segment takes. Its rows are rows of the old ones; SQLite may leave the pages of
// its index half empty.
func (s *Set) grown(w Window) (n int64) {
	for _, g := range s.window(w) {
		n += g.Size()
	}
	return 2*n + 1<<20
}

// MergeNeed is the most memory that Merge takes: one segment that is read, the new one, and what is known of each row.
func (s *Set) MergeNeed(w Window) int64 {
	var scan int64
	for _, g := range s.window(w) {
		scan = max(scan, sqlbox.ScanNeed(g.Size()))
	}
	return scan + sqlbox.FillNeed(s.grown(w)) + 2*int64(s.Folder.Rows())*rowBytes + ahead*(4*domain.MaxDimension+MaxText+MaxTags+4*MaxID)
}

// Merge makes one segment of the window: the items that are there, and the marks that still hide an item before the
// window. Load comes before. It stands where the last segment of the window stood, so that the word of every other
// segment counts as it did.
func (s *Set) Merge(ctx context.Context, w Window) (Merged, error) {
	last := s.last()
	hiding := s.hiding(last, w.From)
	out := Merged{}
	keep := make([][]bool, w.To-w.From+1)
	for n, g := range s.window(w) {
		i := w.From + n
		out.Replaced = append(out.Replaced, g.File)
		keep[n] = make([]bool, len(s.lists[i].hashes))
		for row, h := range s.lists[i].hashes {
			switch {
			case last[h] != i, row >= g.Items && !hiding[h]:
				out.Dropped++
				continue
			case row < g.Items:
				out.Items++
			default:
				out.Marks++
			}
			keep[n][row] = true
		}
	}
	out.Path = SegmentPath(s.Folder.Path, s.Folder.Segments[w.To].Number, out.Items, out.Marks)
	if out.Items+out.Marks == 0 {
		return out, nil
	}
	file := sqlbox.New()
	err := s.piped(ctx,
		func(ctx context.Context, to chan<- []any) error { return s.kept(ctx, w, keep, to) },
		func(ctx context.Context, from <-chan []any) error {
			return s.fill(ctx, w, file, from, out.Items+out.Marks)
		})
	if err != nil {
		file.Close()
		return Merged{}, err
	}
	out.File = file
	return out, nil
}

// piped runs read and write beside each other, the rows going from one to the other, and gives the error of the one
// that failed first. The rows end only when read succeeded: a write that saw them end after a failed read could report
// the missing rows before the reason of the failure is kept. So write watches its context too.
func (s *Set) piped(ctx context.Context, read func(context.Context, chan<- []any) error, write func(context.Context, <-chan []any) error) error {
	rows := make(chan []any, ahead)
	// Each with a goroutine of its own: SQLite is stopped by the goroutine it runs in.
	return together(ctx, 2, []int{0, 1}, func(int) string { return s.Folder.File.ID }, func(ctx context.Context, part int) error {
		if part == 1 {
			return write(ctx, rows)
		}
		err := read(ctx, rows)
		if err == nil {
			close(rows)
		}
		return err
	})
}

// kept reads the segments one after the other and sends the rows to keep, the items first.
func (s *Set) kept(ctx context.Context, w Window, keep [][]bool, to chan<- []any) error {
	send := func(r []any) bool {
		select {
		case to <- r:
			return true
		case <-ctx.Done():
			return false
		}
	}
	var marks []string
	for n, g := range s.window(w) {
		hashes := s.lists[w.From+n].hashes
		if err := s.segment(ctx, g, func(d *sqlbox.DB) error {
			seen, right := 0, true
			err := d.Each(ctx, sqlbox.Stmt{SQL: "SELECT rowid, id, vector, text, tags FROM item ORDER BY rowid"}, func(r sqlbox.Row) bool {
				id := r.Bytes(1)
				// It is the segment whose ids were loaded, row by row.
				if right = seen < len(hashes) && r.Int(0) == int64(seen+1) && hashOf(id) == hashes[seen] && r.Null(2) == (seen >= g.Items); !right {
					return false
				}
				row := seen
				seen++
				switch {
				case !keep[n][row]:
				case row >= g.Items:
					marks = append(marks, string(id))
				default:
					var text any
					if !r.Null(3) {
						text = string(r.Bytes(3))
					}
					return send([]any{string(id), append([]byte(nil), r.Bytes(2)...), text, string(r.Bytes(4)), int64(0)})
				}
				return true
			})
			switch {
			case err != nil:
				return err
			case ctx.Err() != nil:
				return ctx.Err()
			case !right || seen != len(hashes):
				return errRows
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, id := range marks {
		if !send([]any{id, nil, nil, "{}", int64(1)}) {
			return ctx.Err()
		}
	}
	return nil
}

// fill writes the rows that come into the file. Fewer than want is a file that is not to be used.
func (s *Set) fill(ctx context.Context, w Window, file *sqlbox.File, from <-chan []any, want int) error {
	d, err := sqlbox.OpenFill(ctx, file, s.grown(w))
	if err != nil {
		return err
	}
	defer d.Close()
	n := 0
	if err := d.Fill(ctx, createItem, insertItem, func(yield func([]any) bool) {
		for {
			select {
			case r, more := <-from:
				if !more {
					return
				}
				n++
				if !yield(r) {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}); err != nil {
		return err
	}
	// Ended by the context: the rows are not all there, and that is no finding about the segments.
	if err := ctx.Err(); err != nil {
		return err
	}
	if n != want {
		return errRows
	}
	return nil
}
