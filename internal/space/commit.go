package space

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/notes"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"
)

const (
	maxRounds = 20
	maxFiles  = 100_000
	// maxRefs is the most stated references of one version.
	maxRefs = 10_000
	// bufferBody is how much of a body of unknown size is read before its upload starts without a size.
	bufferBody = 16 << 20
	// requestLimit ends one request of a commit's write, and one look at what it did.
	requestLimit = time.Minute
	writeTries   = 4
	changed      = "odin.muninn.space.changed"
	// muninnAuthor writes what nobody asked for.
	muninnAuthor = "muninn"
	// Muninn is that author, for the service that works off the caller's path.
	Muninn = muninnAuthor
)

// Change is one change a caller asks for.
type Change struct {
	Op string
	// FileID is empty for a put that makes a file; Path is then the new file's. For a move, Path is the new path.
	FileID, Path, Kind, MediaType string
	// Base is the version of the file the caller started from: 0 for a new file.
	Base int
	Body io.Reader
	// Size is the length of the body, 0 when it is not known.
	Size       int64
	StatedRefs []domain.Ref
	// Version is the old version a restore brings back, or the version of the template.
	Version  int
	Versions []int // drop
	// After is, for a change of the template, the version that the space had when the steps were chosen.
	After      int
	TemplateID string
	// Seen is the newest commit the caller had seen when it decided on this change; a later change of the file is a
	// conflict. 0 is the newest commit at the start of the write. A removal that was decided from an older state
	// (retention, the trash) sets it.
	Seen uint64
}

// Option changes how one commit is written.
type Option func(*write)

// Idempotent makes a write that is repeated with the same key answer its first commit, for 24 hours.
func Idempotent(key string) Option { return func(w *write) { w.idemKey = key } }

// IdempotentAs is Idempotent for a write whose bytes are not the same twice: request, a hash of what the caller asked
// for, says whether a repeat is the same.
func IdempotentAs(key, request string) Option {
	return func(w *write) { w.idemKey, w.asked = key, request }
}

// InCollections lets the changes touch files under a folder whose name ends .vec. Such a folder is a collection, and
// only what looks after collections may write there.
func InCollections(w *write) { w.collections = true }

// While asks check of every state that the commit would follow, the one it does follow among them. An error of check
// ends the write with that error, and nothing is written. So what a caller decided from a state still holds when its
// commit stands.
func While(check func(*domain.State) error) Option { return func(w *write) { w.while = check } }

// TakingAway is a commit that says in files of its own what is gone. It is taken also when the space is full, as long
// as it makes it larger by at most most bytes: else nobody could make room any more by taking away.
func TakingAway(most int64) Option { return func(w *write) { w.takesAway = most } }

// long lets a commit of Muninn's own hold a change for every file.
func long(w *write) { w.long = w.author == muninnAuthor }

// firstOnly makes a write that is the first commit of the space or a version_conflict.
func firstOnly(w *write) { w.first = true }

// write is one call of Commit.
type write struct {
	sp      *Space
	author  string
	changes []Change
	idemKey string
	asked   string // the hash of the request, when the caller gave it
	idem    *domain.Idem
	first   bool
	long    bool
	// collections is that files in collections may be touched; while, if set, has to hold where the commit is written.
	collections bool
	while       func(*domain.State) error
	takesAway   int64 // how much larger it may make a full space

	key     []byte
	files   []string // the file of each change
	objects []string // of each put: the name of the version's object
	sizes   []int64
	sums    []string
	heads   [][]byte       // of each put: the first bytes, which say the kind of a new file
	said    []notes.Parsed // of each put of a note, and of each older version of one brought back: what it says
	reread  []bool         // the change brings back an older version of a note, which was read
	stored  []string       // the objects this call wrote
	started time.Time
	seen    uint64
	existed map[string]bool
}

// Commit writes the changes as one commit, all or nothing. It gives the commit's
// number and, for each change, the file and its newest version.
func (sp *Space) Commit(ctx context.Context, author string, changes []Change, opts ...Option) (uint64, []domain.Result, error) {
	w := &write{sp: sp, author: author, changes: changes}
	for _, o := range opts {
		o(w)
	}
	if err := w.shape(); err != nil {
		return 0, nil, err
	}
	key, err := sp.key(ctx)
	if err != nil {
		return 0, nil, err
	}
	w.key = key
	defer clear(key)

	// A writer always lists: it never takes a hint for what is new.
	st := sp.held()
	if st == nil {
		st, err = sp.reload(ctx, key)
	} else {
		st, err = sp.refresh(ctx, key, st)
	}
	if err != nil {
		return 0, nil, err
	}
	if w.idem != nil {
		if d, ok := st.Done[w.idem.Key]; ok {
			return w.again(d)
		}
	}
	w.seen, w.existed = st.Head, map[string]bool{}
	for _, c := range changes {
		w.existed[c.FileID] = st.Files[c.FileID] != nil
	}
	// Refused before a byte is uploaded, as far as it can be told without the bytes.
	if _, _, err := w.plan(st); err != nil {
		return 0, nil, err
	}
	if err := w.upload(ctx, st); err != nil {
		w.discard(ctx)
		return 0, nil, err
	}

	for range maxRounds {
		if w.idem != nil {
			if d, ok := st.Done[w.idem.Key]; ok {
				w.discard(ctx)
				return w.same(d)
			}
		}
		c, next, err := w.plan(st)
		if err != nil {
			w.discard(ctx)
			return 0, nil, err
		}
		// A commit that is written later than this could name an object that was already removed as an orphan.
		if sp.s.Clock.Now().Sub(w.started) >= commitWithin {
			w.discard(ctx)
			return 0, nil, errs.New("store_unavailable", map[string]any{"reason": "too_slow"})
		}
		var out outcome
		if sp.s.Conditional() {
			out, err = w.putIfAbsent(ctx, c)
		} else {
			out, err = w.putLocked(ctx, st, c)
		}
		switch out {
		case written:
			return c.Number, w.done(context.WithoutCancel(ctx), next), nil
		case unknown:
			// The commit may be there or may still arrive, so what it names stays.
			return 0, nil, err
		case refused:
			w.discard(ctx)
			return 0, nil, err
		case diverged:
			st, err = sp.reload(ctx, key)
		case taken:
			st, err = w.take(ctx, st, c.Number)
		}
		if err != nil {
			w.discard(ctx)
			return 0, nil, err
		}
	}
	w.discard(ctx)
	return 0, nil, errs.New("store_unavailable", map[string]any{"reason": "busy"})
}

// take brings the loser of a number up to date, past that number.
func (w *write) take(ctx context.Context, st *domain.State, number uint64) (*domain.State, error) {
	st, err := w.sp.refresh(ctx, w.key, st)
	if err != nil || st.Head >= number {
		return st, err
	}
	// The listing does not show the commit yet; it is there by name.
	c, err := w.sp.readCommit(ctx, w.key, number)
	if err != nil {
		return nil, err
	}
	next := st.Clone()
	if err := next.Apply(c); err != nil {
		return nil, w.sp.broken(ctx, err)
	}
	return next, nil
}

func invalid() error { return errs.New("invalid_request") }

// shape refuses what is wrong whatever the space holds.
func (w *write) shape() error {
	most := domain.MaxChanges
	if w.long {
		most = domain.MaxLongChanges
	}
	if len(w.changes) == 0 || len(w.changes) > most || !validAuthor(w.author) {
		return invalid()
	}
	if len(w.idemKey) > 128 {
		return invalid()
	}
	seen := map[string]bool{}
	for _, c := range w.changes {
		if c.FileID != "" {
			if !domain.ValidFile(c.FileID) || seen[c.FileID] {
				return invalid()
			}
			seen[c.FileID] = true
		}
		if c.Op != domain.OpPut && c.Op != domain.OpTemplate && c.FileID == "" {
			return invalid()
		}
		switch c.Op {
		case domain.OpPut:
			if c.Body == nil || c.Size < 0 || (c.FileID == "" && c.Base != 0) || len(c.StatedRefs) > maxRefs ||
				(c.Kind != "" && !slices.Contains([]string{"note", "table", "vectors", "text", "blob"}, c.Kind)) ||
				len(c.MediaType) > 255 || !utf8.ValidString(c.MediaType) {
				return invalid()
			}
			for _, r := range c.StatedRefs {
				if _, _, _, remote := domain.Remote(r.To); r.How != domain.RefStated || r.Name != "" || r.Heading != "" ||
					!remote && !domain.ValidFile(r.To) {
					return invalid()
				}
			}
		case domain.OpTemplate:
			none := w.first && c.TemplateID == "" && c.Version == 0
			if c.FileID != "" || !none && (!ids.Valid(c.TemplateID, "tpl") || c.Version < 1) {
				return invalid()
			}
		case domain.OpMove, domain.OpDelete, domain.OpRestore, domain.OpPurge, domain.OpDrop:
		default:
			return invalid()
		}
	}
	if w.idemKey != "" {
		// The request's hash is set when the bodies were read.
		w.idem = &domain.Idem{Key: idemHash(w.author, w.idemKey)}
	}
	w.files = make([]string, len(w.changes))
	w.objects = make([]string, len(w.changes))
	w.sizes = make([]int64, len(w.changes))
	w.sums = make([]string, len(w.changes))
	w.heads = make([][]byte, len(w.changes))
	w.said = make([]notes.Parsed, len(w.changes))
	w.reread = make([]bool, len(w.changes))
	for i, c := range w.changes {
		w.files[i], w.sizes[i] = c.FileID, c.Size
		if c.Op != domain.OpPut {
			continue
		}
		if c.FileID == "" {
			w.files[i] = ids.New(domain.FilePrefix)
		}
		name, err := VersionName(w.files[i], max(c.Base, 0)+1)
		if err != nil {
			return invalid()
		}
		w.objects[i] = name
	}
	return nil
}

func validAuthor(a string) bool {
	kind, id, _ := strings.Cut(a, ":")
	switch kind {
	case muninnAuthor:
		return a == kind
	case "user":
		// In a space of one's own the user needs no name; in a shared space the commit says which user.
		return a == kind || ids.Valid(id, domain.UserPrefix)
	case "key":
		return ids.Valid(id, "key")
	case "member":
		return ids.Valid(id, domain.UserPrefix)
	}
	return false
}

func conflict(file string, version int) error {
	return errs.New("version_conflict", map[string]any{"file": file, "version": version})
}

// free refuses a path that another file that is not deleted has.
func free(st *domain.State, path, file string, newFile bool) error {
	holder, ok := st.ByPath[strings.ToLower(path)]
	if !ok || holder == file {
		return nil
	}
	h := st.Files[holder]
	switch {
	case h.Path != path:
		return domain.PathError("case_clash")
	case newFile:
		// Two writers made the same file from nothing.
		return conflict(holder, h.Newest())
	}
	return domain.PathError("taken")
}

// plan checks every change against the state and gives the commit that would follow it, with the state after it.
func (w *write) plan(st *domain.State) (domain.Commit, *domain.State, error) {
	if w.first && st.Head > 0 {
		return domain.Commit{}, nil, errs.New("version_conflict", map[string]any{"version": st.Template.Version})
	}
	if w.while != nil {
		if err := w.while(st); err != nil {
			return domain.Commit{}, nil, err
		}
	}
	now := w.sp.s.Clock.Now().UTC().Truncate(time.Millisecond)
	c := domain.Commit{V: domain.ShortForm, Number: st.Head + 1, At: now.Format(domain.TimeForm), Author: w.author,
		Writer: newWriter(), Idem: w.idem}
	work := st.Clone()
	for i, ch := range w.changes {
		e, err := w.entry(work, i, ch)
		if err != nil {
			return c, nil, err
		}
		if err := work.Try(w.author, e, now); err != nil {
			return c, nil, invalid()
		}
		c.Changes = append(c.Changes, e)
	}
	if len(c.Changes) > domain.MaxChanges {
		c.V = domain.CommitForm
	}
	next := st.Clone()
	if err := next.Apply(c); err != nil {
		return c, nil, errs.New("internal_error")
	}
	limit := w.sp.s.Limits(w.sp.id.kind == kindShared).SpaceBytes
	if w.takesAway > 0 && next.Bytes-st.Bytes <= w.takesAway {
		return c, next, nil
	}
	if (next.Bytes > limit && next.Bytes > st.Bytes) || (len(next.Files) > maxFiles && next.Counted() > maxFiles && next.Counted() > st.Counted()) {
		return c, nil, errs.New("space_full")
	}
	return c, next, nil
}

// path holds a new path to its rules. A collection's folder is open to what looks after collections, but for those of
// Muninn itself.
func (w *write) path(p string) error {
	muninn := w.author == muninnAuthor
	if w.collections && domain.InCollection(p) && !strings.HasPrefix(strings.ToLower(p), domain.Reserved) {
		muninn = true
	}
	return domain.CheckPath(p, muninn)
}

func (w *write) entry(st *domain.State, i int, ch Change) (domain.Entry, error) {
	muninn := w.author == muninnAuthor
	e := domain.Entry{Op: ch.Op, File: w.files[i]}
	if ch.Op == domain.OpTemplate {
		if ch.TemplateID == "" {
			return e, nil // none, in the first commit alone
		}
		// A space keeps to one template and takes its versions one by one. Of two that bring it up at once, one does.
		if has := st.Template; ch.Version <= has.Version || ch.After != has.Version || has.Version > 0 && has.ID != ch.TemplateID {
			return e, errs.New("version_conflict", map[string]any{"version": has.Version})
		}
		e.ID, e.Version = ch.TemplateID, ch.Version
		return e, nil
	}
	if ch.Op == domain.OpPut {
		e.Path, e.Kind, e.MediaType = ch.Path, ch.Kind, ch.MediaType
		e.Version, e.Object, e.Size, e.SHA256 = ch.Base+1, w.objects[i], w.sizes[i], w.sums[i]
		said := w.said[i]
		e.Refs, e.Tags, e.Front, e.Unread = slices.Concat(said.Refs, ch.StatedRefs), said.Tags, said.Front, said.Unread
		// A file of this space that is stated has to be there.
		for _, r := range ch.StatedRefs {
			if f := st.Files[r.To]; domain.ValidFile(r.To) && (f == nil || f.DeletedAt != nil || domain.Own(f.Path)) {
				return e, errs.New("invalid_request", map[string]any{"field": "refs"})
			}
		}
		if e.Size > w.sp.s.Limits(w.sp.id.kind == kindShared).FileBytes {
			return e, errs.New("file_too_large")
		}
		if ch.FileID == "" {
			if err := w.path(ch.Path); err != nil {
				return e, err
			}
			if e.Kind == "" {
				// Told from the path and the first bytes, which are there once the body was read.
				e.Kind = domain.KindOf(ch.Path, w.heads[i], "")
			}
			return e, free(st, ch.Path, e.File, true)
		}
	}
	f := st.Files[ch.FileID]
	if f == nil {
		if w.existed[ch.FileID] {
			return e, conflict(ch.FileID, 0)
		}
		return e, errs.New("file_not_found")
	}
	if domain.Own(f.Path) {
		// Every change of a file passes here. What Muninn keeps for itself nobody else changes, whatever the change is
		// and however the file is named: the search index moved elsewhere would be a table with every text in it.
		if !muninn && ch.Op == domain.OpPut {
			return e, domain.PathError("reserved")
		}
		if !muninn {
			return e, errs.New("file_not_found")
		}
		// Kept also by a purge, so that the list of changes can leave it out once the file is gone.
		e.Path = f.Path
	}
	// Whoever could change one file of a collection could make it answer what was never put in, or nothing at all.
	if domain.InCollection(f.Path) && !muninn && !w.collections {
		return e, domain.PathError("inside_collection")
	}
	if ch.Op == domain.OpDrop {
		e.Versions = ch.Versions
		return e, nil // whether these versions can be dropped is Try's to say
	}
	seen := w.seen
	if ch.Seen > 0 {
		seen = ch.Seen
	}
	// A file that another commit touched, or that is no longer what the caller started from.
	trashed := f.DeletedAt != nil && (ch.Op == domain.OpPut || ch.Op == domain.OpMove || ch.Op == domain.OpDelete)
	if f.Touched > seen || ch.Base != f.Newest() || trashed {
		return e, conflict(f.ID, f.Newest())
	}
	switch ch.Op {
	case domain.OpPut:
		e.Path = f.Path
		if e.Kind == "" {
			e.Kind = f.Kind
		}
		if e.MediaType == "" {
			e.MediaType = f.MediaType
		}
	case domain.OpMove:
		if err := w.path(ch.Path); err != nil {
			return e, err
		}
		e.Path = ch.Path
		return e, free(st, ch.Path, f.ID, false)
	case domain.OpRestore:
		e.Version = ch.Version
		if ch.Version != 0 && !slices.ContainsFunc(f.Versions, func(v domain.Version) bool { return v.N == ch.Version && !v.Removed }) {
			return e, errs.New("file_not_found")
		}
		if w.reread[i] {
			said := w.said[i]
			// Which references were stated with a version is not kept: those the file has now stay.
			stated := slices.DeleteFunc(slices.Clone(f.Refs), func(r domain.Ref) bool { return r.How != domain.RefStated })
			e.Said, e.Refs = true, slices.Concat(said.Refs, stated)
			e.Tags, e.Front, e.Unread = said.Tags, said.Front, said.Unread
		}
		if f.DeletedAt != nil {
			return e, free(st, f.Path, f.ID, false)
		}
	}
	return e, nil
}

// meter counts and hashes a body and ends it when it passes the limit.
type meter struct {
	r        io.Reader
	n, limit int64
	sum      hash.Hash
	head     []byte
	err      error
	// text is the body of a note, kept while it may still be parsed; long says that it is past that.
	note, long bool
	text       []byte
}

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	m.n += int64(n)
	m.sum.Write(p[:n])
	m.head = append(m.head, p[:min(n, domain.KindHead-len(m.head))]...)
	switch {
	case !m.note || m.long:
	case m.n > notes.MaxNote:
		m.long, m.text = true, nil
	default:
		m.text = append(m.text, p[:n]...)
	}
	switch {
	case m.n > m.limit:
		m.err = errs.New("file_too_large")
	case err != nil && err != io.EOF:
		m.err = invalid() // the caller's body broke off
	}
	if m.err != nil {
		return 0, m.err
	}
	return n, err
}

func (w *write) meter(c Change, note bool) *meter {
	return &meter{r: c.Body, note: note, limit: w.sp.s.Limits(w.sp.id.kind == kindShared).FileBytes, sum: sha256.New()}
}

// isNote says whether the put makes a note, as the entry of the commit will.
func isNote(st *domain.State, c Change) bool {
	kind := c.Kind
	if f := st.Files[c.FileID]; f != nil && kind == "" {
		kind = f.Kind
	}
	// The ending alone makes a note: the first bytes say nothing about it.
	return domain.KindOf(c.Path, nil, kind) == domain.KindNote
}

// upload stores the bytes of every put, before any commit names them.
func (w *write) upload(ctx context.Context, st *domain.State) error {
	w.started = w.sp.s.Clock.Now()
	for i, c := range w.changes {
		if c.Op == domain.OpRestore && c.Version != 0 {
			if err := w.readAgain(ctx, st, i, c); err != nil {
				return err
			}
		}
		if c.Op != domain.OpPut {
			continue
		}
		m := w.meter(c, isNote(st, c))
		name := w.objects[i]
		sealed := seal.Encrypt(w.key, w.sp.id.Object(name), m)
		w.stored = append(w.stored, name)
		err := w.put(ctx, name, sealed, c.Size)
		if m.err != nil {
			return m.err
		}
		if err != nil {
			return err
		}
		// A body longer than it was said to be would have been stored cut.
		if rest, err := io.Copy(io.Discard, sealed); m.err != nil {
			return m.err
		} else if err != nil || rest != 0 {
			return invalid()
		}
		if c.Size > 0 && m.n != c.Size {
			return invalid()
		}
		w.sizes[i], w.sums[i], w.heads[i] = m.n, hex.EncodeToString(m.sum.Sum(nil)), m.head
		switch {
		case m.long:
			w.said[i].Unread = []string{notes.UnreadBody}
		case m.note:
			w.said[i] = notes.Parse(m.text)
		}
	}
	if w.idem != nil {
		w.idem.Request = w.request()
	}
	return nil
}

// readAgain reads the older version of a note that a restore brings back, so that its commit says what that text says
// and a replay has nothing to parse. A text that cannot be read, or is not the one that was stored, ends the write.
func (w *write) readAgain(ctx context.Context, st *domain.State, i int, c Change) error {
	f := st.Files[c.FileID]
	if f == nil || f.Kind != domain.KindNote {
		return nil
	}
	at := slices.IndexFunc(f.Versions, func(v domain.Version) bool { return v.N == c.Version && !v.Removed })
	if at < 0 {
		return errs.New("file_not_found")
	}
	v := f.Versions[at]
	body, err := w.sp.OpenObject(ctx, v.Object)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	sum := sha256.New()
	from := io.TeeReader(body, sum)
	text, err := io.ReadAll(io.LimitReader(from, notes.MaxNote+1))
	var rest int64
	if err == nil {
		rest, err = io.Copy(io.Discard, from)
	}
	switch {
	case errors.Is(err, seal.ErrSource):
		return errs.New("store_unavailable", map[string]any{"store": "object"})
	case err != nil:
		return w.sp.broken(ctx, err)
	case int64(len(text))+rest != v.Size || hex.EncodeToString(sum.Sum(nil)) != v.SHA256:
		return w.sp.broken(ctx, logError{})
	}
	w.reread[i] = true
	if len(text) > notes.MaxNote {
		w.said[i].Unread = []string{notes.UnreadBody}
	} else {
		w.said[i] = notes.Parse(text)
	}
	return nil
}

func (w *write) put(ctx context.Context, name string, sealed io.Reader, size int64) error {
	key := w.sp.id.Key(name)
	if size > 0 {
		return w.sp.s.Objects.Put(ctx, key, sealed, seal.Size(size))
	}
	// Only the sealed bytes are held.
	var head bytes.Buffer
	n, err := io.CopyN(&head, sealed, bufferBody)
	switch {
	case err == io.EOF:
		return w.sp.s.Objects.Put(ctx, key, bytes.NewReader(head.Bytes()), n)
	case err != nil:
		return err
	}
	return w.sp.s.Objects.Put(ctx, key, io.MultiReader(&head, sealed), -1)
}

// discard removes what this call stored. It is called only when no commit of this call is or can come to be. What
// cannot be removed is an orphan and goes later.
func (w *write) discard(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestLimit)
	defer cancel()
	for _, name := range w.stored {
		// Proof: this call stored the object under a name of its own, and its commit cannot come to be.
		if err := w.sp.s.Objects.Delete(ctx, w.sp.id.Key(name)); err != nil {
			logx.Event(ctx, "muninn.object.left", logx.ID(w.sp.id.owner), logx.ErrorKind("store"))
		}
	}
	w.stored = nil
}

func hashOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// request is the hash of what was asked, the bytes of the bodies included.
func (w *write) request() string {
	if w.asked != "" {
		return w.asked
	}
	var all []any
	for i, c := range w.changes {
		all = append(all, []any{c.Op, c.FileID, c.Path, c.Kind, c.MediaType, c.Base, w.sums[i], c.StatedRefs, c.Version,
			c.Versions, c.TemplateID})
	}
	b, _ := json.Marshal(all) // strings and numbers only
	return hashOf(b)
}

// again answers a repeat that was seen before anything was uploaded: the bodies are read to compare them.
func (w *write) again(d domain.Done) (uint64, []domain.Result, error) {
	for i, c := range w.changes {
		if c.Op != domain.OpPut || w.asked != "" {
			continue
		}
		m := w.meter(c, false)
		if _, err := io.Copy(io.Discard, m); err != nil {
			return 0, nil, err
		}
		w.sums[i] = hex.EncodeToString(m.sum.Sum(nil))
	}
	w.idem.Request = w.request()
	return w.same(d)
}

// same answers the first commit of the key if this is the same request.
func (w *write) same(d domain.Done) (uint64, []domain.Result, error) {
	if d.Request != w.idem.Request {
		return 0, nil, errs.New("idempotency_conflict")
	}
	return d.Commit, slices.Clone(d.Results), nil
}

// Repeated gives what the commit of an idempotency key did, if the space knows the key: for a caller that would
// otherwise do the work of the request again. Another request under the key is a conflict.
func (sp *Space) Repeated(ctx context.Context, author, key, request string) (uint64, []domain.Result, bool, error) {
	st, err := sp.State(ctx)
	if err != nil {
		return 0, nil, false, err
	}
	d, ok := st.Done[idemHash(author, key)]
	if !ok {
		return 0, nil, false, nil
	}
	w := &write{idem: &domain.Idem{Request: request}}
	n, results, err := w.same(d)
	return n, results, true, err
}

// idemHash is how the state knows an idempotency key: it is its author's.
func idemHash(author, key string) string { return hashOf([]byte(author + "\x00" + key)) }

func newWriter() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never returns an error
	return hex.EncodeToString(b)
}

// outcome is what became of one try to write a commit.
type outcome int

const (
	written  outcome = iota // the commit is this number
	taken                   // another commit is, and this one never will be
	diverged                // the held state does not agree with the log
	refused                 // nothing was written and nothing will be
	unknown                 // it cannot be told
)

func (w *write) seal(c domain.Commit) (name string, object []byte, err error) {
	b, err := json.Marshal(c)
	if err != nil || len(b) > maxCommit {
		return "", nil, invalid()
	}
	name = LogName(c.Number)
	object, err = io.ReadAll(seal.Encrypt(w.key, w.sp.id.Object(name), bytes.NewReader(b)))
	return name, object, err
}

// look reads the commit of a number also when the caller has gone, to learn what a write did.
func (w *write) look(ctx context.Context, n uint64) (domain.Commit, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestLimit)
	defer cancel()
	return w.sp.readCommit(ctx, w.key, n)
}

// putIfAbsent writes log/<number> with the store's condition. The answer of the store is not trusted: when it is not
// a plain yes, what is there says what happened. A try that was not answered is repeated with the same bytes and
// the same number, so that it can never become a second commit.
func (w *write) putIfAbsent(ctx context.Context, c domain.Commit) (outcome, error) {
	name, object, err := w.seal(c)
	if err != nil {
		return refused, err
	}
	var failed error
	unanswered := false
	for try := range writeTries {
		if try > 0 {
			if w.sp.s.Clock.Now().Sub(w.started) >= commitWithin || pause(ctx, time.Duration(try)*10*time.Millisecond) != nil {
				break
			}
		}
		req, cancel := context.WithTimeout(ctx, requestLimit)
		ok, err := w.sp.s.Objects.PutIfAbsent(req, w.sp.id.Key(name), bytes.NewReader(object), int64(len(object)))
		cancel()
		if ok && err == nil {
			return written, nil
		}
		if err != nil {
			unanswered, failed = true, err
		}
		got, readErr := w.look(ctx, c.Number)
		switch {
		case readErr == nil && got.Writer == c.Writer:
			return written, nil
		case readErr == nil:
			return taken, nil
		case errs.Is(readErr, "not_found"):
			if failed == nil {
				failed = errs.New("store_unavailable", map[string]any{"store": "object"})
			}
		case !unanswered && (errors.Is(readErr, seal.ErrCorrupt) || errors.Is(readErr, ErrLog) ||
			errors.Is(readErr, domain.ErrBadObject) || errors.Is(readErr, domain.ErrNewerForm)):
			// The store said the number is taken, by something that is not this commit.
			return refused, readErr
		default:
			return unknown, readErr
		}
	}
	return unknown, failed
}

// putLocked writes log/<number> under the lock of the space, for a store without the condition.
func (w *write) putLocked(ctx context.Context, st *domain.State, c domain.Commit) (outcome, error) {
	name, object, err := w.seal(c)
	if err != nil {
		return refused, err
	}
	held, err := w.sp.s.Lock(ctx, w.sp.id.owner)
	if err != nil {
		return refused, err
	}
	release := held.Release
	defer func() { release() }()
	if _, err := w.sp.readCommit(held, w.key, c.Number); err == nil {
		return taken, nil
	} else if !errs.Is(err, "not_found") {
		return refused, err
	}
	// An emptied cache can have let another writer replace the commit this state ends with.
	if st.Head > 0 {
		last, err := w.sp.readCommit(held, w.key, st.Head)
		switch {
		case err == nil && last.Writer != st.Writer:
			return diverged, nil
		case err != nil && !errs.Is(err, "not_found"):
			return refused, err
		}
	}
	if !held.Still() {
		return refused, errs.New("cache_unavailable")
	}
	putErr := w.sp.s.Objects.Put(held, w.sp.id.Key(name), bytes.NewReader(object), int64(len(object)))
	got, readErr := w.sp.readCommit(held, w.key, c.Number)
	switch {
	case readErr == nil && got.Writer == c.Writer:
		return written, nil
	case readErr == nil && putErr == nil:
		return taken, nil // written over: the lock was lost
	}
	release = held.Keep
	if putErr != nil {
		return unknown, putErr
	}
	return unknown, readErr
}

// done keeps the new state and tells the others. None of it can fail the write, and each heals by itself.
func (w *write) done(ctx context.Context, next *domain.State) []domain.Result {
	s, owner := w.sp.s, w.sp.id.owner
	w.sp.hold(next)
	ctx, cancel := context.WithTimeout(ctx, requestLimit)
	defer cancel()
	failed := func(kind logx.Word) { logx.Event(ctx, "muninn.commit.not_told", logx.ID(owner), logx.ErrorKind(kind)) }
	if s.Cache.Set(ctx, cache.Key("muninn", "head", owner), strconv.FormatUint(next.Head, 10), domain.IdemLife) != nil ||
		w.sp.tellSize(ctx, next) != nil {
		failed("cache")
	}
	actor := queue.Actor{}
	switch kind, id, _ := strings.Cut(w.author, ":"); kind {
	case "user":
		if id != "" {
			actor = queue.Actor{Kind: "user", ID: id}
		} else if w.sp.id.kind == kindUser {
			actor = queue.Actor{Kind: "user", ID: owner}
		}
	case "key":
		actor = queue.Actor{Kind: "key", ID: id}
	case "member":
		actor = queue.Actor{Kind: "user", ID: id}
	}
	if s.Queue.Publish(ctx, changed, actor, map[string]any{"space": owner, "commit": next.Head}) != nil {
		failed("queue")
	}
	results := make([]domain.Result, len(w.changes))
	for i := range w.changes {
		results[i].File = w.files[i]
		if f := next.Files[w.files[i]]; f != nil {
			results[i].Version = f.Newest()
		}
	}
	return results
}
