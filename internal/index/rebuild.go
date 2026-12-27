package index

// A collection is built anew into a generation of its own, under .muninn/rebuild: ordinary segments, one part a time,
// which no reader looks at. When every live item is in it with its present text, one commit moves the parts into the
// folder of the collection, behind the old segments, and writes the new description. No format changes, and no commit
// holds more than domain.MaxChanges, so an older version beside this one reads everything.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

// RebuildDir is where the generations lie, each under the id of the description of its collection.
const RebuildDir = domain.Reserved + "rebuild/"

const (
	// A part is what one turn embeds: so many items, and no more characters than one call takes.
	partItems = 64
	// partsAtSwitch is the most parts that are moved into a collection; more are joined first.
	partsAtSwitch = 40
	// joinAt is how many fresh parts are joined into one while the rest is built.
	joinAt = 16
	// keepFor is how long a part that was paid for waits for a space that another works on, busyWait between two tries.
	keepFor  = 5 * time.Minute
	busyWait = time.Second
)

var partName = regexp.MustCompile(`^\.muninn/rebuild/([^/]+)/([0-9]{1,18})-([0-9]{1,9})/p([0-9]{12})-([0-9]{1,9})\.db$`)

// part is one file of a generation.
type part struct {
	file      *domain.File
	of        string // the id of the description of its collection
	number    int64  // of the order
	dimension int
	seq       uint64
	items     int
}

func partPath(of string, number int64, dimension int, seq uint64, items int) string {
	return fmt.Sprintf("%s%s/%d-%d/p%012d-%d.db", RebuildDir, of, number, dimension, seq, items)
}

// parts are the files of all generations of a space, in the order they were written.
func parts(st *domain.State) (out []part) {
	for _, f := range st.Files {
		m := partName.FindStringSubmatch(f.Path)
		if m == nil {
			continue
		}
		p := part{file: f, of: m[1]}
		p.number, _ = strconv.ParseInt(m[2], 10, 64) // digits by the expression
		p.dimension, _ = strconv.Atoi(m[3])
		p.seq, _ = strconv.ParseUint(m[4], 10, 64)
		p.items, _ = strconv.Atoi(m[5])
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b part) int { return int(int64(a.seq) - int64(b.seq)) })
	return out
}

func samePart(a, b part) bool { return a.file.ID == b.file.ID && a.file.Newest() == b.file.Newest() }

func sizeOf(f *domain.File) int64 { return f.Versions[len(f.Versions)-1].Size }

// step is what a turn on the collections of a space came to.
type step struct {
	done   bool // nothing is left to do here
	failed int  // collections that cannot be built
	held   string
}

// visit is what was read of one space, for as long as it is worked on: of each file the ids and sums of its rows,
// never a vector, and the texts of the parts that come next.
type visit struct {
	owner string
	rows  map[string][]row      // by object, which never changes
	queue map[string][]vec.Item // by the id of the description of a collection
}

// row is one row of a segment: an item, or with gone the mark that its id is gone.
type row struct {
	id     string
	sum    [32]byte
	gone   bool
	bare   bool // no text
	vector int  // its length
}

// standing is where an id stands now.
type standing struct {
	row
	seg int
}

func (w *Worker) visiting(owner string) *visit {
	if w.seen == nil || w.seen.owner != owner {
		w.seen = &visit{owner: owner, rows: map[string][]row{}, queue: map[string][]vec.Item{}}
	}
	return w.seen
}

func newest(f *domain.File) domain.Version { return f.Versions[len(f.Versions)-1] }

// over lays the segments of one folder over each other, a later one deciding, and reads only the files that this visit
// has not read. again is which segments hold an id that a later one holds too.
func (w *Worker) over(ctx context.Context, sp *space.Space, id space.ID, f vec.Folder, segments []vec.Segment) (
	now map[string]standing, again map[int]bool, err error) {
	v := w.visiting(id.Owner())
	of := w.folderSet(sp, id, f, segments)
	now, again = map[string]standing{}, map[int]bool{}
	for i, g := range segments {
		object := newest(g.File).Object
		rows, ok := v.rows[object]
		if !ok {
			if err := of.Rows(ctx, i, func(it vec.Item, gone bool) {
				rows = append(rows, row{id: it.ID, sum: digest(it), gone: gone, bare: it.Text == nil || strings.TrimSpace(*it.Text) == "",
					vector: len(it.Vector)})
			}); err != nil {
				return nil, nil, err
			}
			v.rows[object] = rows
		}
		for _, r := range rows {
			if was, ok := now[r.id]; ok {
				again[was.seg] = true
			}
			if r.gone {
				delete(now, r.id)
			} else {
				now[r.id] = standing{r, i}
			}
		}
	}
	return now, again, nil
}

// folderSet reads these files as the segments of a collection.
func (w *Worker) folderSet(sp *space.Space, id space.ID, f vec.Folder, segments []vec.Segment) *vec.Set {
	return &vec.Set{Folder: vec.Folder{Path: f.Path, File: f.File, Segments: segments}, Space: id.Owner(), Cache: &w.known,
		Open: func(ctx context.Context, v domain.Version) (io.ReadCloser, error) {
			return sp.OpenObject(ctx, v.Object)
		}}
}

func segmentsOf(gen []part) (out []vec.Segment) {
	for _, x := range gen {
		out = append(out, vec.Segment{File: x.file, Number: x.seq, Items: x.items})
	}
	return out
}

// wanted are the items of one part that have to be embedded, of one collection.
type wanted struct {
	folder vec.Folder
	items  []vec.Item
}

func (w *Worker) setOf(ctx context.Context, sp *space.Space, id space.ID, f vec.Folder) (*vec.Set, error) {
	return w.known.Ready(ctx, id.Owner(), f, func(ctx context.Context, v domain.Version) (io.ReadCloser, error) {
		return sp.OpenObject(ctx, v.Object)
	})
}

// act is what a turn does under the lock and the lease: a commit that checks the state it was made from.
type act func(ctx context.Context, sp *space.Space, lease *space.Lease) error

// collectionsTurn does one turn. It reads without the lock of this copy and the lease of the space, commits with both,
// and asks Huginn with neither.
func (w *Worker) collectionsTurn(ctx context.Context, id space.ID, p *pass) (out step, err error) {
	// What is done without the lock is guarded and timed as a unit is.
	within, stop := context.WithTimeout(ctx, unitFor)
	defer stop()
	err = guarded(within, func(ctx context.Context) error {
		out, err = w.oneTurn(ctx, id, p)
		return err
	})
	return out, err
}

func (w *Worker) oneTurn(ctx context.Context, id space.ID, p *pass) (out step, err error) {
	// No other copy builds in this space meanwhile, so none pays for the same texts.
	own, ok, err := w.Spaces.Lease(ctx, "reindex-space", id.Owner(), leaseLife)
	if err != nil || !ok {
		return out, errors.Join(err, errBusyIf(!ok))
	}
	defer own.Release(ctx)
	// Another copy may have given the order a new number: what this one would remove or note is then not its own.
	all, err := w.Orders.Orders(ctx)
	if err != nil {
		return out, err
	}
	if now := target(slices.DeleteFunc(all, func(o domain.Order) bool { return o.Done }), p.name); now.Number != p.target.Number {
		return out, errStale
	}
	sp, found, err := w.enter(ctx, id)
	if err != nil || !found {
		return step{done: err == nil}, err
	}
	defer sp.Forget()
	out, do, want, err := w.look(ctx, sp, id, p)
	switch {
	case err != nil:
		return out, err
	case do != nil:
		return out, w.turn(ctx, id, do)
	case want == nil:
		return out, nil
	}
	if w.left(embedCalls) {
		return step{held: heldEmbedding}, nil
	}
	var texts []string
	for _, it := range want.items {
		texts = append(texts, *it.Text)
	}
	got, err := w.Embed.As(ctx, p.name, embed.Collection, texts)
	switch {
	case errors.Is(err, embed.ErrInput):
		var refused []refusal
		got, refused, err = w.oneByOne(ctx, p, texts)
		if err != nil {
			w.leave(embedCalls, 0)
			out.held = heldEmbedding
			if len(got.List) == 0 {
				return out, nil
			}
			// What was answered is paid for, and is kept.
			want.items = want.items[:len(got.List)]
		}
		for _, i := range refused {
			// The item is named by a sum of its id: an id is the user's own words.
			sum := sha256.Sum256([]byte(want.items[i.at].ID))
			if err := w.Orders.Refuse(ctx, p.target.Number, domain.Rebuilt{Owner: id.Owner(), File: want.folder.File.ID,
				Item: hex.EncodeToString(sum[:8]), State: domain.RebuildFailed, Reason: i.reason}, w.Clock.Now()); err != nil {
				return out, err
			}
		}
	case err != nil:
		// Huginn is the same for every space: its calls are left alone, and nothing else.
		w.leave(embedCalls, 0)
		return step{held: heldEmbedding}, nil
	case got.Dimension != p.target.Dimension:
		return step{}, errors.Join(w.retarget(ctx, p, p.name, got.Dimension), errChanged)
	}
	if out.held == "" {
		w.well(embedCalls)
	}
	for i := range want.items {
		want.items[i].Vector = got.List[i]
	}
	// The part is paid for: another who has the space just now is waited for, with the vectors in hand.
	for until := time.Now().Add(keepFor); ; {
		err = w.turn(ctx, id, func(ctx context.Context, sp *space.Space, lease *space.Lease) error {
			return w.keep(ctx, sp, id, lease, p, want)
		})
		if !errors.Is(err, errBusy) || time.Now().After(until) {
			return out, err
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(busyWait):
		}
	}
}

type refusal struct {
	at     int
	reason string
}

// oneByOne asks each text of a refused call alone. One that is refused alone is refused for good: it gets a vector of
// zeros, which in a collection that Muninn embeds stands for none. The text stays, and a search by meaning passes it by.
// What is only for now is an error, and so is a name that does not take a plain word either.
func (w *Worker) oneByOne(ctx context.Context, p *pass, texts []string) (out embed.Vectors, refused []refusal, err error) {
	if _, _, err := w.Embed.Learn(ctx); err != nil {
		return out, nil, err
	}
	for i, text := range texts {
		got, err := w.Embed.As(ctx, p.name, embed.Collection, []string{text})
		switch {
		case errors.Is(err, embed.ErrInput):
			refused = append(refused, refusal{i, "text_not_taken"})
			out.List = append(out.List, make([]byte, 4*p.target.Dimension))
		case err != nil:
			return out, refused, err
		case got.Dimension != p.target.Dimension:
			// The caller sees it and aims anew.
			return got, nil, nil
		default:
			out.List = append(out.List, got.List[0])
		}
	}
	out.Dimension = p.target.Dimension
	return out, refused, nil
}

func errBusyIf(busy bool) error {
	if busy {
		return errBusy
	}
	return nil
}

// digest stands for what an item says: the vector of a part is that of an item as long as this is the same.
func digest(it vec.Item) [32]byte {
	text := "-"
	if it.Text != nil {
		text = "+" + *it.Text
	}
	return sha256.Sum256([]byte(strconv.Itoa(len(text)) + " " + text + it.Tags))
}

// look finds the next thing to do in the collections of a space, and does it unless it needs Huginn.
func (w *Worker) look(ctx context.Context, sp *space.Space, id space.ID, p *pass) (step, act, *wanted, error) {
	owner := id.Owner()
	st, err := sp.State(ctx)
	if err != nil {
		return step{}, nil, nil, err
	}
	rows, err := w.Orders.Collections(ctx, p.target.Number, owner)
	if err != nil {
		return step{}, nil, nil, err
	}
	folders := vec.Folders(st)
	live := map[string]vec.Folder{}
	for _, f := range folders {
		if f.Live() {
			live[f.File.ID] = f
		}
	}
	// A generation of a collection that is gone, of another order or length, or of one that is ended, goes.
	mine := map[string][]part{}
	var stray []part
	for _, x := range parts(st) {
		_, there := live[x.of]
		r, noted := rows[x.of]
		if !there || p.target.Dimension > 0 && (x.number != p.target.Number || x.dimension != p.target.Dimension) ||
			noted && r.State != domain.RebuildSwitching && r.State != domain.RebuildWaiting {
			stray = append(stray, x)
			continue
		}
		mine[x.of] = append(mine[x.of], x)
	}
	if len(stray) > 0 {
		gone := stray[:min(len(stray), domain.MaxChanges)]
		return step{}, func(ctx context.Context, sp *space.Space, lease *space.Lease) error {
			return w.replace(ctx, sp, lease, nil, gone)
		}, nil, nil
	}
	var out step
	var kept []string
	full := false
	for _, f := range folders {
		if !f.Live() {
			continue
		}
		r, noted := rows[f.File.ID]
		if noted && r.State == domain.RebuildDone {
			continue
		}
		if noted && r.State == domain.RebuildFailed {
			out.failed, kept = out.failed+1, append(kept, f.File.ID)
			continue
		}
		write := func(state, reason string, missing int64) error {
			return w.Orders.Note(ctx, p.target.Number, domain.Rebuilt{Owner: owner, File: f.File.ID, State: state,
				Reason: reason, Missing: missing}, w.Clock.Now())
		}
		note := func(state, reason string) (step, act, *wanted, error) {
			return step{}, nil, nil, write(state, reason, 0)
		}
		if noted && r.State == domain.RebuildSwitching && f.File.Newest() > r.Base {
			// The switch stands. What is left of the old segments goes, the oldest first: nothing comes back by that.
			var old []string
			var changes []space.Change
			for _, s := range f.Segments {
				if s.Number < r.First && len(changes) < domain.MaxChanges {
					changes = append(changes, space.Change{Op: domain.OpPurge, FileID: s.File.ID, Base: s.File.Newest()})
					old = append(old, s.File.ID)
				}
			}
			if len(changes) == 0 {
				return note(domain.RebuildDone, "")
			}
			return step{}, func(ctx context.Context, sp *space.Space, lease *space.Lease) error {
				return w.commit(ctx, sp, lease, f, changes, old, 0)
			}, nil, nil
		}
		set, err := w.setOf(ctx, sp, id, f)
		if err != nil {
			if reason := permanent(err); reason != "" {
				return note(domain.RebuildFailed, reason)
			}
			return step{}, nil, nil, err
		}
		if !set.What.Embed {
			continue
		}
		// Without the name nothing is built, but what was deleted still leaves the parts.
		if !p.vectors() && len(mine[f.File.ID]) == 0 {
			if p.name == "" {
				continue
			}
			return step{held: heldEmbedding}, nil, nil, nil
		}
		// One that was made after the order, with its name and length, was made by the same model.
		if made, err := time.Parse(domain.TimeForm, set.What.MadeAt); p.vectors() && err == nil && made.After(time.UnixMilli(p.target.Number)) &&
			set.What.EmbedName == p.name && set.What.Dimension == p.target.Dimension {
			return note(domain.RebuildDone, "")
		}
		do, want, err := w.rebuild(ctx, sp, id, p, st, set, mine[f.File.ID])
		if errors.Is(err, errWaits) {
			if p.name == "" {
				continue
			}
			return step{held: heldEmbedding}, nil, nil, nil
		}
		var room noRoom
		if errors.As(err, &room) {
			// The parts are kept: a higher limit or freed room lets the order go on.
			if err := write(domain.RebuildWaiting, heldFull, room.missing); err != nil {
				return step{}, nil, nil, err
			}
			full = true
			continue
		}
		var failed failure
		if errors.As(err, &failed) {
			return step{}, nil, nil, write(domain.RebuildFailed, failed.reason, failed.missing)
		}
		if reason := permanent(err); reason != "" {
			return note(domain.RebuildFailed, reason)
		}
		return step{}, do, want, err
	}
	if len(kept) > 0 {
		// The ids: a path is the user's own words.
		w.teller().Raise(ctx, otherAlert+"."+owner, "critical", alert.Daily, map[string]any{"space": owner, "collections": strings.Join(kept, ", ")})
	}
	if full {
		out.held = heldFull
		return out, nil, nil, nil
	}
	out.done = true
	return out, nil, nil, nil
}

// errWaits is a collection whose parts are clean and that waits for the name or its length.
var errWaits = errors.New("index: the collection waits for the embedding name")

// orphans removes the parts of collections that are gone: their items are removed with them, not at the next visit of
// an order.
func (w *Worker) orphans(ctx context.Context, sp *space.Space, lease *space.Lease) error {
	st, err := sp.State(ctx)
	if err != nil {
		return err
	}
	all := parts(st)
	if len(all) == 0 {
		return nil
	}
	live := map[string]bool{}
	for _, f := range vec.Folders(st) {
		if f.Live() {
			live[f.File.ID] = true
		}
	}
	gone := slices.DeleteFunc(all, func(x part) bool { return live[x.of] })
	for len(gone) > 0 {
		n := min(len(gone), domain.MaxChanges)
		if err := w.replace(ctx, sp, lease, nil, gone[:n]); err != nil {
			return err
		}
		gone = gone[n:]
	}
	return nil
}

// failure is why one collection cannot be built, and for a full space how many bytes of room are missing.
type failure struct {
	reason  string
	missing int64
}

func (f failure) Error() string { return "index: the collection cannot be built: " + f.reason }

// noRoom is a collection that is built and whose switch the limit of its space does not let through yet.
type noRoom struct{ missing int64 }

func (noRoom) Error() string { return "index: the space has no room for the collection" }

// queueBytes is how many bytes of texts one reading takes for the parts that come next.
const queueBytes = 8 << 20

// rebuild says what comes next for one collection: what is no longer so goes from its parts, the items of the next part
// are embedded, small parts are joined, or the switch is made. Every turn does one of these.
func (w *Worker) rebuild(ctx context.Context, sp *space.Space, id space.ID, p *pass, st *domain.State, set *vec.Set, gen []part) (act, *wanted, error) {
	f := set.Folder
	// An id and its sum take about so much, here and in the parts.
	if int64(f.Rows())*400+queueBytes*2 > w.Memory() {
		return nil, nil, failure{reason: "memory"}
	}
	live, _, err := w.over(ctx, sp, id, f, f.Segments)
	if err != nil {
		return nil, nil, err
	}
	of := w.folderSet(sp, id, f, segmentsOf(gen))
	have, dirty, err := w.over(ctx, sp, id, f, of.Folder.Segments)
	if err != nil {
		return nil, nil, err
	}
	for name, h := range have {
		if l, ok := live[name]; !ok || l.sum != h.sum {
			dirty[h.seg] = true
		}
	}
	// What was deleted or written anew goes from the parts before anything else.
	if len(dirty) > 0 {
		var from []int
		for i := range gen {
			if dirty[i] && len(from) < 8 {
				from = append(from, i)
			}
		}
		do, err := w.join(ctx, p, of, gen, from, func(i int, it vec.Item) bool {
			h, ok := have[it.ID]
			l := live[it.ID]
			return ok && h.seg == i && h.sum == digest(it) && l.sum == h.sum
		})
		return do, nil, err
	}
	if !p.vectors() {
		return nil, nil, errWaits
	}
	missing := map[string]standing{}
	for name, l := range live {
		if h, ok := have[name]; !ok || h.sum != l.sum {
			// Without a text it keeps its vector, which fits only when the length is the same.
			if l.bare && l.vector != 4*p.target.Dimension {
				return nil, nil, failure{reason: "item_without_text"}
			}
			missing[name] = l
		}
	}
	if len(missing) > 0 {
		// Looked at before the first paid call: longer vectors have to fit the space.
		if grown := int64(len(live)) * 4 * int64(p.target.Dimension-set.What.Dimension); len(gen) == 0 && grown > 0 {
			if over := st.Bytes + grown - w.Spaces.Limits(id.Shared()).SpaceBytes; over > 0 {
				return nil, nil, failure{reason: heldFull, missing: over}
			}
		}
		if from := fresh(gen); from != nil {
			do, err := w.join(ctx, p, of, gen, from, nil)
			return do, nil, err
		}
		return w.next(ctx, sp, id, p, st, f, gen, live, missing)
	}
	if from := w.small(p, gen, len(have)); from != nil {
		do, err := w.join(ctx, p, of, gen, from, nil)
		return do, nil, err
	}
	return w.switchTo(ctx, id, p, st, set, gen)
}

// next takes the items of the next part from what was read, and reads on when nothing is left of that.
func (w *Worker) next(ctx context.Context, sp *space.Space, id space.ID, p *pass, st *domain.State, f vec.Folder, gen []part,
	live, missing map[string]standing) (act, *wanted, error) {
	v := w.visiting(id.Owner())
	still := func(it vec.Item) bool {
		l, ok := missing[it.ID]
		return ok && l.sum == digest(it)
	}
	queue := slices.DeleteFunc(v.queue[f.File.ID], func(it vec.Item) bool { return !still(it) })
	if len(queue) == 0 {
		holding := map[int]bool{}
		for _, l := range missing {
			holding[l.seg] = true
		}
		set := w.folderSet(sp, id, f, f.Segments)
		for i, size := 0, 0; i < len(f.Segments) && size < queueBytes; i++ {
			if !holding[i] {
				continue
			}
			if err := set.Rows(ctx, i, func(it vec.Item, gone bool) {
				if gone || size >= queueBytes || live[it.ID].seg != i || !still(it) {
					return
				}
				if it.Text != nil && strings.TrimSpace(*it.Text) != "" {
					it.Vector = nil
					size += len(*it.Text)
				} else {
					size += len(it.Vector)
				}
				queue = append(queue, it)
			}); err != nil {
				return nil, nil, err
			}
		}
	}
	var texts, bare []vec.Item
	characters := 0
	for len(queue) > 0 && len(texts)+len(bare) < partItems {
		it := queue[0]
		if it.Text == nil || strings.TrimSpace(*it.Text) == "" {
			bare = append(bare, it)
		} else {
			// One part is one call: a call that fails loses no other's answer.
			n := utf8.RuneCountInString(*it.Text)
			if len(texts) > 0 && characters+n > embed.MaxCharacters {
				break
			}
			characters += n
			texts = append(texts, it)
		}
		queue = queue[1:]
	}
	v.queue[f.File.ID] = queue
	if len(bare) > 0 {
		// Those with a text are read again.
		v.queue[f.File.ID] = nil
		do, err := w.write(ctx, p, f, gen, bare, nil)
		return do, nil, err
	}
	return nil, &wanted{folder: f, items: texts}, nil
}

// fresh are the parts that no joining has touched; so many of them are joined while the rest is still being built, so
// that there are never thousands and none is written again and again.
func fresh(gen []part) []int {
	var from []int
	for i, x := range gen {
		if x.items > partItems {
			from = from[:0]
			continue
		}
		if from = append(from, i); len(from) == joinAt {
			return from
		}
	}
	return nil
}

// small gives neighbours that are to be joined before the switch: what fits one segment, and more while the parts are
// too many to be moved in one commit.
func (w *Worker) small(p *pass, gen []part, items int) []int {
	bounds := w.Bounds()
	rows := bounds.Rows
	if len(gen) > partsAtSwitch {
		rows = max(rows, 2*items/partsAtSwitch+1)
	}
	for from := range gen {
		n, size := gen[from].items, sizeOf(gen[from].file)
		to := from + 1
		for ; to < len(gen) && n+gen[to].items <= rows && size+sizeOf(gen[to].file) <= bounds.Bytes && to-from < domain.MaxChanges-1; to++ {
			n, size = n+gen[to].items, size+sizeOf(gen[to].file)
		}
		if to > from+1 {
			out := make([]int, 0, to-from)
			for i := from; i < to; i++ {
				out = append(out, i)
			}
			return out
		}
	}
	return nil
}

// join reads these parts and says how the rows that take says are written into one part instead of them. No text is
// embedded.
func (w *Worker) join(ctx context.Context, p *pass, of *vec.Set, gen []part, from []int, take func(at int, it vec.Item) bool) (act, error) {
	var items []vec.Item
	var gone []part
	var size int64
	for _, i := range from {
		if size += sizeOf(gen[i].file); size > w.Bounds().Bytes && len(gone) > 0 {
			break
		}
		if err := of.Rows(ctx, i, func(it vec.Item, _ bool) {
			if take == nil || take(i, it) {
				items = append(items, it)
			}
		}); err != nil {
			return nil, err
		}
		gone = append(gone, gen[i])
	}
	return w.write(ctx, p, of.Folder, gen, items, gone)
}

// write says how one part of the items, when there are any, is made and the parts gone are removed, in one commit.
func (w *Worker) write(_ context.Context, p *pass, f vec.Folder, gen []part, items []vec.Item, gone []part) (act, error) {
	seq := uint64(1)
	if len(gen) > 0 {
		seq = gen[len(gen)-1].seq + 1
	}
	of, number, dimension := f.File.ID, p.target.Number, p.target.Dimension
	return func(ctx context.Context, sp *space.Space, lease *space.Lease) error {
		var changes []space.Change
		if len(items) > 0 {
			file, err := vec.Build(ctx, items, nil)
			if err != nil {
				return err
			}
			defer file.Close()
			changes = append(changes, space.Change{Op: domain.OpPut, Path: partPath(of, number, dimension, seq, len(items)),
				Kind: domain.KindVectors, Body: file.Reader(), Size: file.Size()})
		}
		return w.replace(ctx, sp, lease, changes, gone)
	}, nil
}

// replace commits the changes together with the removal of these parts.
func (w *Worker) replace(ctx context.Context, sp *space.Space, lease *space.Lease, changes []space.Change, gone []part) error {
	var old []string
	var size int64
	for _, c := range changes {
		size += c.Size
	}
	for _, x := range gone {
		changes = append(changes, space.Change{Op: domain.OpPurge, FileID: x.file.ID, Base: x.file.Newest()})
		old = append(old, x.file.ID)
	}
	if len(changes) == 0 {
		return nil
	}
	return w.commit(ctx, sp, lease, vec.Folder{}, changes, old, size)
}

// commit writes what Muninn builds. With a folder it stands only while that is as it was read. A full space takes it
// too: it holds no more than what is there already, for a short time.
func (w *Worker) commit(ctx context.Context, sp *space.Space, lease *space.Lease, f vec.Folder, changes []space.Change, old []string,
	size int64) error {
	_, _, err := sp.Commit(ctx, space.Muninn, changes, space.InCollections, space.TakingAway(size+1<<20),
		space.While(func(st *domain.State) error {
			if f.File != nil && !vec.FolderAt(st, f.Path).Same(f) || !lease.Still(ctx) {
				return errChanged
			}
			return nil
		}))
	if err != nil {
		return err
	}
	if err := sp.RemoveFiles(ctx, old); err != nil {
		logx.Event(ctx, "muninn.index.objects_left", logx.Count(len(old)))
	}
	return nil
}

// keep writes the part that was paid for, with what is still so: what changed or was deleted meanwhile is left out.
func (w *Worker) keep(ctx context.Context, sp *space.Space, id space.ID, lease *space.Lease, p *pass, want *wanted) error {
	st, err := sp.State(ctx)
	if err != nil {
		return err
	}
	f := vec.FolderAt(st, want.folder.Path)
	if !f.Live() || f.File.ID != want.folder.File.ID {
		return nil
	}
	items := want.items
	if !f.Same(want.folder) {
		live, _, err := w.over(ctx, sp, id, f, f.Segments)
		if err != nil {
			return err
		}
		items = slices.DeleteFunc(slices.Clone(items), func(it vec.Item) bool {
			l, there := live[it.ID]
			return !there || l.sum != digest(it)
		})
	}
	var gen []part
	for _, x := range parts(st) {
		if x.of == f.File.ID && x.number == p.target.Number && x.dimension == p.target.Dimension {
			gen = append(gen, x)
		}
	}
	do, err := w.write(ctx, p, f, gen, items, nil)
	if err != nil {
		return err
	}
	return do(ctx, sp, lease)
}

// switchTo makes the generation the collection, in one commit that stands only if both are as they were read.
func (w *Worker) switchTo(ctx context.Context, id space.ID, p *pass, st *domain.State, set *vec.Set, gen []part) (act, *wanted, error) {
	f := set.Folder
	if len(gen) > domain.MaxChanges-1 {
		return nil, nil, failure{reason: "too_large"}
	}
	what := set.What
	what.Dimension, what.EmbedName = p.target.Dimension, p.name
	b, err := what.Encode()
	if err != nil {
		return nil, nil, err
	}
	changes := []space.Change{{Op: domain.OpPut, FileID: f.File.ID, Path: f.File.Path, Base: f.File.Newest(), Kind: domain.KindVectors,
		Body: bytes.NewReader(b), Size: int64(len(b))}}
	first := f.Next()
	for i, x := range gen {
		changes = append(changes, space.Change{Op: domain.OpMove, FileID: x.file.ID, Base: x.file.Newest(),
			Path: vec.SegmentPath(f.Path, first+uint64(i), x.items, 0)})
	}
	var old []string
	for _, s := range f.Segments {
		if len(changes) == domain.MaxChanges {
			break
		}
		changes = append(changes, space.Change{Op: domain.OpPurge, FileID: s.File.ID, Base: s.File.Newest()})
		old = append(old, s.File.ID)
	}
	// What the new segments take is let through, for the old ones that stay until the next commit. The space as it is
	// at the end has to be within its limit, or no larger than now.
	var takes, leaves int64
	for _, x := range gen {
		takes += sizeOf(x.file)
	}
	for _, s := range f.Segments {
		leaves += s.Size()
	}
	if over := st.Bytes + takes - leaves - w.Spaces.Limits(id.Shared()).SpaceBytes; over > 0 && takes > leaves {
		return nil, nil, noRoom{over}
	}
	// Noted first: a copy that stops here finds by the version of the description whether the switch stood.
	if err := w.Orders.Note(ctx, p.target.Number, domain.Rebuilt{Owner: set.Space, File: f.File.ID, State: domain.RebuildSwitching,
		Base: f.File.Newest(), First: first}, w.Clock.Now()); err != nil {
		return nil, nil, errs.New("store_unavailable", map[string]any{"store": "rqlite"})
	}
	return func(ctx context.Context, sp *space.Space, lease *space.Lease) error {
		_, _, err := sp.Commit(ctx, space.Muninn, changes, space.InCollections, space.TakingAway(takes+1<<20),
			space.While(func(st *domain.State) error {
				now := slices.DeleteFunc(parts(st), func(x part) bool { return x.of != f.File.ID })
				if !vec.FolderAt(st, f.Path).Same(f) || !slices.EqualFunc(now, gen, samePart) || !lease.Still(ctx) {
					return errChanged
				}
				return nil
			}))
		if err != nil {
			return err
		}
		if err := sp.RemoveFiles(ctx, old); err != nil {
			logx.Event(ctx, "muninn.index.objects_left", logx.Count(len(old)))
		}
		return nil
	}, nil, nil
}
