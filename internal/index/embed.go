package index

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/logx"
)

const (
	// One commit of vectors has those of so many calls at most, or of as many as this time lets through.
	callsAtOnce = 16
	callsFor    = 3 * time.Minute
	// embedCalls is what is left alone after a call that failed: Huginn is the same for every space.
	embedCalls = "embed"
)

// embedName is a space whose vectors have another length than its index.
func embedName(owner string) string { return "embed:" + owner }

// errCalls is a call that failed: the pieces wait, and nothing else does.
var errCalls = errors.New("index: no vectors were given")

// vectorless works on the spaces whose pieces wait for vectors. The rows in the space say which pieces these are, so
// nothing is lost when the service stops or the cache is emptied.
func (w *Worker) vectorless(ctx context.Context) error {
	if w.Embed.Set() == "" {
		return nil
	}
	if err := w.late(ctx, embedKey, pendingKey, pendingAfter, embedAlert); err != nil {
		return err
	}
	all, err := w.members(ctx, embedKey)
	if err != nil {
		return err
	}
	for i, owner := range all {
		// What was written or deleted meanwhile goes first.
		if i > 0 {
			if err := w.notes(ctx); err != nil {
				return err
			}
		}
		if w.pausing() || ctx.Err() != nil || w.left(embedCalls) {
			return ctx.Err()
		}
		if w.left(embedName(owner)) {
			continue
		}
		done, err := w.vectorsOf(ctx, owner)
		if errors.Is(err, errBusy) {
			continue
		}
		if errors.Is(err, errCalls) {
			w.leave(embedCalls, 0)
			continue
		}
		if err != nil || !done {
			continue
		}
		if err := errors.Join(w.Cache.SRem(ctx, embedKey, owner), w.Cache.Del(ctx, pendingKey(owner))); err != nil {
			return err
		}
	}
	return nil
}

// waits is a piece that waits for its vector.
type waits struct {
	row  int64
	seq  int
	file string
	path string
	kind string
	text string
}

// answer is what Huginn gave for one piece: the vector of this text, or nil when it takes none of it.
type answer struct {
	text   string
	vector []byte
}

type pieceKey struct {
	file string
	seq  int
}

// vectorsOf makes vectors for the pieces of a space that wait, and says whether none is left. Huginn is asked with
// neither the lock of this copy nor the lease of the space, so that writing is followed meanwhile.
func (w *Worker) vectorsOf(ctx context.Context, owner string) (done bool, err error) {
	id, err := space.NewID(w.Tenant, owner)
	if err != nil {
		return false, err
	}
	// No other copy asks for the pieces of this space meanwhile, so none pays for the same texts.
	own, ok, err := w.Spaces.Lease(ctx, "vectors", owner, leaseLife)
	if err != nil || !ok {
		return false, errors.Join(err, errBusyIf(!ok))
	}
	defer own.Release(ctx)
	var list []waits
	var name string
	lost := false
	err = w.turn(ctx, id, func(ctx context.Context, sp *space.Space, _ *space.Lease) error {
		x, err := w.indexOf(ctx, sp, id, &done)
		if err != nil || x == nil {
			return err
		}
		defer x.close()
		if name = w.Embed.Set(); name == "" {
			return nil // it went away in this moment: the pieces wait
		}
		if x.meta.EmbedName != name {
			w.otherName(ctx, id)
			return nil
		}
		var gone []waits
		list, gone, err = x.waiting(ctx, callsAtOnce*embed.MaxInputs)
		lost = len(gone) > 0
		return err
	})
	if err != nil || len(list) == 0 && !lost {
		return done, err
	}
	answers := map[pieceKey]answer{}
	var failed error
	within, stop := context.WithTimeout(ctx, unitFor)
	defer stop()
	err = guarded(within, func(ctx context.Context) error {
		began := time.Now()
		for from := 0; from < len(list) && time.Since(began) < callsFor && failed == nil; from += embed.MaxInputs {
			part := list[from:min(from+embed.MaxInputs, len(list))]
			var vectors [][]byte
			vectors, failed = w.ask(ctx, part, name, began.Add(callsFor))
			// Also after a failed call: what came before it is paid for, and is kept.
			for i, v := range vectors {
				answers[pieceKey{part[i].file, part[i].seq}] = answer{part[i].text, v}
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	// What is paid for waits for a space that another works on.
	for until := time.Now().Add(keepFor); ; {
		err = w.turn(ctx, id, func(ctx context.Context, sp *space.Space, lease *space.Lease) (err error) {
			done, err = w.keepAnswers(ctx, sp, id, lease, name, answers)
			if errors.Is(err, errChanged) {
				return nil // the next look begins again
			}
			return err
		})
		if !errors.Is(err, errBusy) || time.Now().After(until) {
			break
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(busyWait):
		}
	}
	switch {
	case err != nil:
		return false, err
	case failed != nil:
		return false, errCalls
	}
	w.well(embedCalls)
	return done, nil
}

// indexOf reads the index of a space, or nil when there is nothing to do there; done is then whether nothing waits.
func (w *Worker) indexOf(ctx context.Context, sp *space.Space, id space.ID, done *bool) (*indexed, error) {
	x, err := w.readIndex(ctx, sp)
	if errors.Is(err, errDamagedIndex) {
		// It is built again first.
		*done = true
		return nil, errors.Join(w.Cache.Del(ctx, search.SeenKey(id.Owner())), w.Cache.SAdd(ctx, waitingKey, id.Owner()))
	}
	if err != nil {
		return nil, err
	}
	if *done = x.rows == 0; *done {
		x.close()
		return nil, nil
	}
	return x, nil
}

// otherName leaves a space whose vectors are of another name: the two say nothing about each other, and the owner
// orders the index anew.
func (w *Worker) otherName(ctx context.Context, id space.ID) {
	w.teller().Raise(ctx, otherAlert+"."+id.Owner(), "critical", alert.Daily, map[string]any{"space": id.Owner()})
	w.leave(embedName(id.Owner()), closedWait)
}

// keepAnswers writes the answers that are still those of a waiting piece, and ends the waiting of these, in one commit.
func (w *Worker) keepAnswers(ctx context.Context, sp *space.Space, id space.ID, lease *space.Lease, name string,
	answers map[pieceKey]answer) (done bool, err error) {
	x, err := w.indexOf(ctx, sp, id, &done)
	if err != nil || x == nil {
		return done, err
	}
	defer x.close()
	if x.meta.EmbedName != name {
		return false, nil
	}
	list, lost, err := x.waiting(ctx, x.rows)
	if err != nil {
		return false, err
	}
	stmts := make([]sqlbox.Stmt, 0, len(answers)+len(lost)+4)
	gone := func(file string, seq int) {
		stmts = append(stmts, sqlbox.Stmt{SQL: "DELETE FROM pending_embed WHERE file = ?1 AND seq = ?2", Params: []any{file, int64(seq)}})
	}
	for _, p := range lost {
		gone(p.file, p.seq)
	}
	var items []vec.Item
	dimension := x.meta.Dimension
	for _, p := range list {
		a, ok := answers[pieceKey{p.file, p.seq}]
		if !ok || a.text != p.text {
			continue
		}
		if a.vector == nil {
			gone(p.file, p.seq) // no vector can be had of this text; its words are found
			continue
		}
		if dimension == 0 {
			dimension = len(a.vector) / 4
		}
		if len(a.vector) != 4*dimension {
			w.otherName(ctx, id)
			return false, nil
		}
		it, err := search.Item(p.file, p.path, p.kind, p.seq, p.row, a.vector)
		if err != nil {
			return false, err
		}
		items = append(items, it)
		gone(p.file, p.seq)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if len(stmts) > 0 {
		x.meta.Dimension = dimension
		if err := w.keepVectors(ctx, sp, id, lease, x, items, append(stmts, x.meta.Write()...)); err != nil {
			return false, err
		}
		w.count("embedded", len(items))
	}
	return x.rows == 0, nil
}

// ask makes one call. When Huginn does not take a text, each is asked for alone, and the vector of one that is not taken
// is nil: else it would keep all others waiting. That is believed only when a plain word is taken. It gives the vectors
// of the first texts only when a later call fails or the time is over.
func (w *Worker) ask(ctx context.Context, list []waits, name string, until time.Time) ([][]byte, error) {
	texts := make([]string, len(list))
	for i, p := range list {
		texts[i] = p.text
	}
	got, err := w.call(ctx, texts, name)
	if !errors.Is(err, embed.ErrInput) {
		return got, err
	}
	if _, err := w.call(ctx, []string{"word"}, name); err != nil {
		return nil, err
	}
	out := make([][]byte, 0, len(texts))
	for i, t := range texts {
		if i > 0 && time.Now().After(until) {
			break
		}
		one, err := w.call(ctx, []string{t}, name)
		if errors.Is(err, embed.ErrInput) {
			logx.Event(ctx, "muninn.embed.text_refused", logx.ID(list[i].file))
			out = append(out, nil)
			continue
		}
		if err != nil {
			return out, err
		}
		out = append(out, one[0])
	}
	return out, nil
}

func (w *Worker) call(ctx context.Context, texts []string, name string) ([][]byte, error) {
	got, err := w.Embed.Embed(ctx, embed.Index, texts)
	if err == nil && got.Name != name {
		return nil, errCalls // the setting changed in this moment
	}
	return got.List, err
}

// waiting reads the pieces that wait, at most most of them, and the rows of those that are not there any more.
func (x *indexed) waiting(ctx context.Context, most int) (list, lost []waits, err error) {
	type key struct {
		file string
		seq  int
	}
	d, err := sqlbox.OpenRead(ctx, x.db)
	if err != nil {
		return nil, nil, err
	}
	defer d.Close()
	rows := map[key]bool{}
	if err := d.Each(ctx, sqlbox.Stmt{SQL: "SELECT file, seq FROM pending_embed ORDER BY file, seq LIMIT ?1", Params: []any{int64(most)}}, func(r sqlbox.Row) bool {
		rows[key{string(r.Bytes(0)), int(r.Int(1))}] = true
		return true
	}); err != nil {
		return nil, nil, err
	}
	err = d.Each(ctx, sqlbox.Stmt{SQL: "SELECT rowid, file, seq, path, kind, heading, text FROM piece"}, func(r sqlbox.Row) bool {
		k := key{string(r.Bytes(1)), int(r.Int(2))}
		if rows[k] {
			delete(rows, k)
			text := string(r.Bytes(6))
			if heading := string(bytes.TrimSpace(r.Bytes(5))); heading != "" {
				text = heading + "\n\n" + text
			}
			list = append(list, waits{r.Int(0), k.seq, k.file, string(r.Bytes(3)), string(r.Bytes(4)), text})
		}
		return len(rows) > 0
	})
	for k := range rows {
		lost = append(lost, waits{file: k.file, seq: k.seq})
	}
	return list, lost, err
}

// keepVectors writes the vectors as a segment of the collection of the index, which it makes with the first ones.
func (w *Worker) keepVectors(ctx context.Context, sp *space.Space, id space.ID, lease *space.Lease, x *indexed, items []vec.Item, stmts []sqlbox.Stmt) error {
	var err error
	if x.rows, err = x.write(ctx, stmts, 2*x.db.Size()+1<<20); err != nil {
		return err
	}
	var more []space.Change
	if len(items) > 0 {
		number := x.vec.Next()
		if !x.vec.Live() {
			for _, f := range x.vec.Files() {
				more = append(more, space.Change{Op: domain.OpPurge, FileID: f.ID, Base: f.Newest()})
			}
			b, err := vec.New(x.meta.Dimension, "", w.Clock.Now()).Embedding(x.meta.EmbedName).Encode()
			if err != nil {
				return err
			}
			more = append(more, space.Change{Op: domain.OpPut, Path: vec.DescriptionPath(domain.SearchCollection), Kind: domain.KindVectors,
				MediaType: "application/json", Body: bytes.NewReader(b), Size: int64(len(b))})
		}
		file, err := vec.Build(ctx, items, nil)
		if err != nil {
			return err
		}
		defer file.Close()
		more = append(more, space.Change{Op: domain.OpPut, Path: vec.SegmentPath(domain.SearchCollection, number, len(items), 0),
			Kind: domain.KindVectors, Body: file.Reader(), Size: file.Size()})
	}
	_, err = w.store(ctx, sp, lease, x, more)
	return err
}
