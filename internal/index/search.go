package index

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

// The search index follows the commits. All that is known of it lies in the space: the
// cache only says what need not be looked at.

const (
	// One commit of the index takes in so many files, or as many as have so much text. Many files are many commits.
	roundFiles = 500
	roundText  = 8 << 20
	// maxRounds is how many commits one look at a space makes before others have their turn.
	maxRounds = 10
	// reading is how many files are read at once.
	reading = 8
	// behindAfter is how long a space may wait before it is told, pendingAfter how long pieces may wait for vectors.
	behindAfter  = 5 * time.Minute
	pendingAfter = 10 * time.Minute

	behindAlert = "muninn.index.behind"
	embedAlert  = "muninn.embed.behind"
	otherAlert  = "muninn.embed.changed" // with the id of the space after it
)

// embedKey is the set of the spaces that have pieces without a vector.
var embedKey = cache.Key("muninn", "embed", "queue")

func behindKey(owner string) string  { return cache.Key("muninn", "index", "behind", owner) }
func pendingKey(owner string) string { return cache.Key("muninn", "embed", "since", owner) }

// ordered gives the numbers of the newest orders: to build the vectors anew, and all of the index.
func (w *Worker) ordered(ctx context.Context) (meaning, all int64, err error) {
	if w.Orders == nil {
		return 0, 0, nil
	}
	orders, err := w.Orders.Orders(ctx)
	if err != nil {
		return 0, 0, errs.New("store_unavailable", map[string]any{"store": "rqlite"})
	}
	for _, o := range orders {
		if o.Kind == search.ReindexAll {
			all = o.Number
		} else {
			meaning = o.Number
		}
	}
	return max(meaning, all), all, nil
}

// indexed is the search index of a space as one state of it has it.
type indexed struct {
	st   *domain.State
	file *domain.File // of the words; nil when there is none
	vec  vec.Folder
	meta search.Meta
	done map[string]int // the version of each file whose pieces are in it
	rows int            // that wait for a vector
	all  int            // pieces in the index
	db   *sqlbox.File   // in memory; whoever got the index closes it
}

func (x *indexed) close() {
	if x.db != nil {
		x.db.Close()
	}
}

// errDamagedVectors is vectors of the index that do not read. Only for these is every vector paid for again.
var errDamagedVectors = errors.New("index: the vectors of the search index do not read")

var errDamagedIndex = errors.New("index: the search index does not read")

// readIndex reads the index. One that cannot be read is taken for none: it is built from the files again.
func (w *Worker) readIndex(ctx context.Context, sp *space.Space) (*indexed, error) {
	st, err := sp.State(ctx)
	if err != nil {
		return nil, err
	}
	x := &indexed{st: st, file: st.At(domain.SearchFile), vec: vec.FolderAt(st, domain.SearchCollection), done: map[string]int{}}
	if x.file == nil {
		return x, nil
	}
	v := x.file.Versions[len(x.file.Versions)-1]
	if sqlbox.WriteNeed(v.Size)+roundText > w.Memory() {
		return nil, errs.New("file_too_large")
	}
	body, err := sp.OpenObject(ctx, v.Object)
	if err != nil {
		return nil, err
	}
	x.db, err = sqlbox.Load(body, v.Size)
	_ = body.Close()
	damaged := func() (*indexed, error) {
		logx.Event(ctx, "muninn.index.search_damaged", logx.ID(x.file.ID))
		x.close()
		return &indexed{st: st, file: x.file, vec: x.vec, done: map[string]int{}}, errDamagedIndex
	}
	if errs.Is(err, "sql_refused") {
		x.db = nil
		return damaged() // not a table file at all
	}
	if err != nil {
		return nil, err
	}
	err = func() error {
		d, err := sqlbox.OpenRead(ctx, x.db)
		if err != nil {
			return err
		}
		defer d.Close()
		if x.meta, err = search.ReadMeta(ctx, d); err != nil {
			return err
		}
		if err := d.Each(ctx, sqlbox.Stmt{SQL: "SELECT count(*) FROM pending_embed"}, func(r sqlbox.Row) bool { x.rows = int(r.Int(0)); return true }); err != nil {
			return err
		}
		if err := d.Each(ctx, sqlbox.Stmt{SQL: "SELECT count(*) FROM piece"}, func(r sqlbox.Row) bool { x.all = int(r.Int(0)); return true }); err != nil {
			return err
		}
		return d.Each(ctx, sqlbox.Stmt{SQL: "SELECT file, version FROM done"}, func(r sqlbox.Row) bool {
			x.done[string(r.Bytes(0))] = int(r.Int(1))
			return true
		})
	}()
	if errs.Is(err, "sql_refused") {
		return damaged()
	}
	if err != nil {
		x.db.Close()
		return nil, err
	}
	return x, nil
}

// still is the check of every commit of the index: the index is the one that was read, and the space is this copy's.
func (x *indexed) still(ctx context.Context, lease *space.Lease) space.Option {
	return space.While(func(st *domain.State) error {
		now := st.At(domain.SearchFile)
		same := (now == nil) == (x.file == nil) && (now == nil || now.ID == x.file.ID && now.Newest() == x.file.Newest())
		if !same || !vec.FolderAt(st, domain.SearchCollection).Same(x.vec) || !lease.Still(ctx) {
			return errChanged
		}
		return nil
	})
}

// store writes the index back: the new file in the place of the old one, whose objects go at once, since a purged note
// can be in it. A search that finds them gone begins again.
//
// The index is written also into a full space. What it takes counts, but a user who may still delete has to be able to
// find what is left.
func (w *Worker) store(ctx context.Context, sp *space.Space, lease *space.Lease, x *indexed, more []space.Change) (uint64, error) {
	var changes []space.Change
	var old []string
	if x.file != nil {
		changes, old = append(changes, space.Change{Op: domain.OpPurge, FileID: x.file.ID, Base: x.file.Newest()}), append(old, x.file.ID)
	}
	for _, c := range more {
		if c.Op == domain.OpPurge {
			old = append(old, c.FileID)
		}
	}
	changes = append(append(changes, more...), space.Change{Op: domain.OpPut, Path: domain.SearchFile, Kind: domain.KindTable,
		Body: x.db.Reader(), Size: x.db.Size()})
	n, _, err := sp.Commit(ctx, space.Muninn, changes, space.InCollections, space.TakingAway(math.MaxInt64), x.still(ctx, lease))
	if err != nil {
		return 0, err
	}
	if err := sp.RemoveFiles(ctx, old); err != nil {
		logx.Event(ctx, "muninn.index.objects_left", logx.Count(len(old)))
	}
	return n, nil
}

// words brings the index up to the space, and says up to which commit that is.
func (w *Worker) words(ctx context.Context, sp *space.Space, id space.ID, lease *space.Lease) (seen uint64, more bool, err error) {
	owner := id.Owner()
	anew := false
	if err := w.orphans(ctx, sp, lease); err != nil {
		return 0, false, err
	}
	for range maxRounds {
		meaning, all, err := w.ordered(ctx)
		if err != nil {
			return 0, false, err
		}
		st, err := sp.State(ctx)
		if err != nil {
			return 0, false, err
		}
		if v, _, err := w.Cache.Get(ctx, search.SeenKey(owner)); err != nil {
			return 0, false, err
		} else if v == search.Seen(st.Head, meaning, w.Embed.Set()) {
			return st.Head, false, nil
		}
		name := w.Embed.Set()
		head, whole, err := w.round(ctx, sp, id, lease, name, meaning, all, anew)
		if errors.Is(err, errChanged) {
			continue
		}
		if errors.Is(err, errDamagedVectors) && !anew {
			anew = true // vectors that do not read are made again
			continue
		}
		anew = false
		if err != nil {
			return 0, false, err
		}
		if whole {
			return head, false, w.Cache.Set(ctx, search.SeenKey(owner), search.Seen(head, meaning, name), markLife)
		}
	}
	return 0, true, nil
}

// round is one commit of the index, or none when nothing is to be done. whole says that nothing is left. anew has the
// vectors made again.
func (w *Worker) round(ctx context.Context, sp *space.Space, id space.ID, lease *space.Lease, name string, meaning, all int64, anew bool) (head uint64, whole bool, err error) {
	x, err := w.readIndex(ctx, sp)
	damaged := errors.Is(err, errDamagedIndex)
	if err != nil && !damaged {
		return 0, false, err
	}
	defer x.close()
	// Without a name nothing could make the vectors again, so an order waits for the name and what is there stays.
	if name == "" && x.meta.EmbedName != "" {
		meaning, all = 0, 0
	}
	fresh := x.db == nil || damaged || x.meta.Reindex < all
	// Also when the installation has a name for the first time: what is there has no vectors yet.
	again := fresh || anew || x.meta.Reindex < meaning || name != "" && x.meta.EmbedName == ""

	want := map[string]*domain.File{}
	for _, f := range x.st.Files {
		if search.Indexed(f) {
			want[f.ID] = f
		}
	}
	if x.file == nil && len(want) == 0 && len(x.vec.Files()) == 0 {
		return x.st.Head, true, nil // a space without a text has no index
	}
	if again {
		// So many files of the vectors that they do not fit one commit go before.
		if gone, err := w.emptied(ctx, sp, lease, x); err != nil || gone {
			return 0, false, err
		}
	}
	if fresh {
		if x.db != nil {
			x.db.Close()
		}
		x.db, x.done, x.rows, x.meta = sqlbox.New(), map[string]int{}, 0, search.Meta{}
	}
	var changed, gone []string
	for file, f := range want {
		if v, ok := x.done[file]; !ok || v != f.Newest() {
			changed = append(changed, file)
		}
	}
	for file := range x.done {
		if want[file] == nil {
			gone = append(gone, file)
		}
	}
	if len(changed)+len(gone) == 0 && !again {
		if x.rows > 0 {
			err = w.pend(ctx, id.Owner(), name)
		}
		return x.st.Head, true, err
	}
	slices.Sort(changed)
	slices.Sort(gone)
	texts, err := w.texts(ctx, sp, want, changed[:min(len(changed), roundFiles)])
	if err != nil {
		return 0, false, err
	}
	whole = len(texts) == len(changed)

	old, list, err := x.forget(ctx, slices.Concat(gone, keys(texts)))
	if err != nil {
		return 0, false, err
	}
	if again {
		if name != "" {
			x.meta.EmbedName = name
		}
		x.meta.Dimension, x.meta.Reindex = 0, max(meaning, x.meta.Reindex)
	}
	// Also while the name is away: the pieces wait for its return.
	vectors := x.meta.EmbedName != ""
	if fresh {
		list = append(search.Schema(), list...)
	} else if again {
		list = append(list, sqlbox.Stmt{SQL: "DELETE FROM pending_embed"})
		if vectors {
			list = append(list, sqlbox.Stmt{SQL: "INSERT INTO pending_embed (file, version, seq) SELECT file, version, seq FROM piece"})
		}
	}
	size := x.db.Size()
	if again {
		size *= 2 // the rows of all that waits are never larger than what is there
	}
	for _, t := range texts {
		f := want[t.file]
		tags, _ := json.Marshal(append([]string{}, f.Tags...))
		front, _ := json.Marshal(f.Front)
		for i, p := range t.pieces {
			if i > 0 {
				tags, front = nil, nil // once is enough: they can be longer than all the text
			}
			size += 4 * int64(len(p.Text)+len(p.Heading)+len(tags)+len(front)+len(f.Path)+400)
			list = append(list, sqlbox.Stmt{SQL: `INSERT INTO piece (text, heading, file, version, seq, path, kind, tags, front) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)`,
				Params: []any{p.Text, p.Heading, f.ID, int64(t.version), int64(p.Seq), f.Path, f.Kind, string(tags), string(front)}})
			if vectors {
				list = append(list, sqlbox.Stmt{SQL: "INSERT OR REPLACE INTO pending_embed (file, version, seq) VALUES (?1, ?2, ?3)",
					Params: []any{f.ID, int64(t.version), int64(p.Seq)}})
			}
		}
		list = append(list, sqlbox.Stmt{SQL: "INSERT OR REPLACE INTO done (file, version) VALUES (?1, ?2)", Params: []any{f.ID, int64(t.version)}})
	}
	if whole {
		x.meta.Commit = x.st.Head
	}
	if x.rows, err = x.write(ctx, append(list, x.meta.Write()...), size+1<<20); err != nil {
		return 0, false, err
	}

	var more []space.Change
	if again {
		for _, f := range x.vec.Files() {
			more = append(more, space.Change{Op: domain.OpPurge, FileID: f.ID, Base: f.Newest()})
		}
	} else if x.vec.Live() && len(old) > 0 {
		marks, end, err := w.unvector(ctx, sp, id, x, old)
		if err != nil {
			return 0, false, err
		}
		defer end()
		more = append(more, marks...)
		if len(marks) > 0 && len(gone) > 0 {
			// Before the commit: were it after, a stop between the two would keep the vectors for a week.
			if err := w.Cache.Set(ctx, deadKey(x.vec.File.ID), atOnce, markLife); err != nil {
				return 0, false, err
			}
		}
	}
	n, err := w.store(ctx, sp, lease, x, more)
	if err != nil {
		return 0, false, err
	}
	w.count("indexed", len(texts)+len(gone))
	logx.Event(ctx, "muninn.index.searchable", logx.ID(id.Owner()), logx.Count(len(texts)+len(gone)))
	if again {
		w.well(embedName(id.Owner()))
		w.teller().Clear(ctx, otherAlert+"."+id.Owner())
	}
	if x.rows > 0 {
		if err := w.pend(ctx, id.Owner(), name); err != nil {
			return 0, false, err
		}
	}
	head = x.st.Head
	if n == head+1 {
		head = n // the commit of the index itself, which asks for nothing
	}
	return head, whole, nil
}

// emptied removes files of the vectors when there are more than one commit takes beside the rest.
func (w *Worker) emptied(ctx context.Context, sp *space.Space, lease *space.Lease, x *indexed) (bool, error) {
	files := x.vec.Files()
	if len(files) <= domain.MaxChanges-10 {
		return false, nil
	}
	var changes []space.Change
	var ids []string
	for _, f := range files[len(files)-min(len(files)-1, domain.MaxChanges):] {
		changes, ids = append(changes, space.Change{Op: domain.OpPurge, FileID: f.ID, Base: f.Newest()}), append(ids, f.ID)
	}
	if _, _, err := sp.Commit(ctx, space.Muninn, changes, space.InCollections, x.still(ctx, lease)); err != nil {
		return false, err
	}
	return true, sp.RemoveFiles(ctx, ids)
}

// cut is a file and the pieces it became.
type cut struct {
	file    string
	version int
	pieces  []search.Piece
}

func keys(all []cut) []string {
	var out []string
	for _, c := range all {
		out = append(out, c.file)
	}
	return out
}

// texts reads the files and cuts them, up to roundText of text. At least one is read.
func (w *Worker) texts(ctx context.Context, sp *space.Space, want map[string]*domain.File, files []string) ([]cut, error) {
	var total int64
	for i, id := range files {
		v := want[id].Versions[len(want[id].Versions)-1]
		if total += min(v.Size, search.MaxText); total > roundText && i > 0 {
			files = files[:i]
			break
		}
	}
	out, failed := make([]cut, len(files)), make([]error, len(files))
	var all sync.WaitGroup
	turn := make(chan struct{}, reading)
	for i, id := range files {
		all.Go(func() {
			turn <- struct{}{}
			defer func() { <-turn }()
			failed[i] = guarded(ctx, func(ctx context.Context) error {
				f := want[id]
				v := f.Versions[len(f.Versions)-1]
				body, err := sp.OpenObject(ctx, v.Object)
				if err != nil {
					return err
				}
				defer func() { _ = body.Close() }()
				b, err := io.ReadAll(io.LimitReader(body, search.MaxText))
				out[i] = cut{id, v.N, search.Cut(f.Kind, b)}
				return err
			})
		})
	}
	all.Wait()
	return out, errors.Join(failed...)
}

// forget gives the statements that take the pieces of the files away, and the names of the vectors of these pieces.
func (x *indexed) forget(ctx context.Context, files []string) (items []string, list []sqlbox.Stmt, err error) {
	known := map[string]bool{}
	for _, f := range files {
		if _, ok := x.done[f]; ok {
			known[f] = true
			list = append(list, sqlbox.Stmt{SQL: "DELETE FROM done WHERE file = ?1", Params: []any{f}},
				sqlbox.Stmt{SQL: "DELETE FROM pending_embed WHERE file = ?1", Params: []any{f}})
		}
	}
	if len(known) == 0 {
		return nil, nil, nil
	}
	d, err := sqlbox.OpenScan(ctx, x.db)
	if err != nil {
		return nil, nil, err
	}
	defer d.Close()
	err = d.Each(ctx, sqlbox.Stmt{SQL: "SELECT rowid, file, seq FROM piece"}, func(r sqlbox.Row) bool {
		if known[string(r.Bytes(1))] {
			items = append(items, search.ItemID(string(r.Bytes(1)), int(r.Int(2))))
			list = append(list, sqlbox.Stmt{SQL: "DELETE FROM piece WHERE rowid = ?1", Params: []any{r.Int(0)}})
		}
		return true
	})
	return items, list, err
}

// write runs the statements on the table file, which may grow to most bytes, and says how many pieces then wait.
func (x *indexed) write(ctx context.Context, list []sqlbox.Stmt, most int64) (waiting int, err error) {
	d, err := sqlbox.OpenWrite(ctx, x.db, most)
	if err != nil {
		return 0, err
	}
	defer d.Close()
	if err := d.Erase(ctx); err != nil {
		return 0, err
	}
	if _, err := d.Exec(ctx, list); err != nil {
		return 0, err
	}
	err = d.Each(ctx, sqlbox.Stmt{SQL: "SELECT count(*) FROM pending_embed"}, func(r sqlbox.Row) bool { waiting = int(r.Int(0)); return true })
	return waiting, err
}

// vectors opens the collection of the index, with the ids of its items.
func (w *Worker) vectors(ctx context.Context, sp *space.Space, id space.ID, f vec.Folder) (*vec.Set, error) {
	set, err := w.known.Ready(ctx, id.Owner(), f, func(ctx context.Context, v domain.Version) (io.ReadCloser, error) {
		return sp.OpenObject(ctx, v.Object)
	})
	if err != nil {
		return nil, err
	}
	if set.LoadNeed() > w.Memory() {
		return nil, errs.New("file_too_large")
	}
	return set, set.Load(ctx)
}

// unvector says in a new segment that the vectors of these pieces are gone.
func (w *Worker) unvector(ctx context.Context, sp *space.Space, id space.ID, x *indexed, items []string) ([]space.Change, func(), error) {
	set, err := w.vectors(ctx, sp, id, x.vec)
	if errs.Is(err, "internal_error") {
		return nil, nil, errDamagedVectors
	}
	if err != nil {
		return nil, nil, err
	}
	var gone []string
	for i, there := range set.There(items) {
		if there {
			gone = append(gone, items[i])
		}
	}
	if len(gone) == 0 {
		return nil, func() {}, nil
	}
	file, err := vec.Build(ctx, nil, gone)
	if err != nil {
		return nil, nil, err
	}
	return []space.Change{{Op: domain.OpPut, Path: set.Path(0, 0, len(gone)), Kind: domain.KindVectors, Body: file.Reader(), Size: file.Size()}},
		file.Close, nil
}

// pend puts a space among those whose pieces wait for vectors, and remembers since when they do.
func (w *Worker) pend(ctx context.Context, owner, name string) error {
	if name == "" {
		return nil
	}
	if _, err := w.since(ctx, pendingKey(owner), pendingAfter); err != nil {
		return err
	}
	return w.Cache.SAdd(ctx, embedKey, owner)
}

// late tells when a space of the set key has waited longer than after, and when none does any more.
func (w *Worker) late(ctx context.Context, key string, since func(owner string) string, after time.Duration, name string) error {
	all, err := w.Cache.SMembers(ctx, key)
	if err != nil {
		return err
	}
	n := 0
	for _, owner := range all {
		old, err := w.since(ctx, since(owner), after)
		if err != nil {
			return err
		}
		if old {
			n++
		}
	}
	if n > 0 {
		w.teller().Raise(ctx, name, "warning", alert.Daily, map[string]any{"spaces": n})
	} else {
		w.teller().Clear(ctx, name)
	}
	return nil
}
