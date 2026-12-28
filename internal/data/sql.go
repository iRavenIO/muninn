package data

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/show"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
)

func noFile() error { return errs.New("file_not_found") }

func refused(reason string) error {
	return errs.New("sql_refused", map[string]any{"reason": reason})
}

// named reads what a request calls a file: its id, or its path, with or without path: before it.
func named(name string) (id, path string, err error) {
	if name == "" {
		return "", "", httpx.Invalid("file")
	}
	if domain.ValidFile(name) {
		return name, "", nil
	}
	// Without a path the opening would be one of the whole space.
	if path = strings.TrimPrefix(name, "path:"); path == "" {
		return "", "", noFile()
	}
	return "", path, nil
}

// table reads the space for the one file that name says, and gives the file and the number of the version.
func (h *Handlers) table(r *http.Request, a who.Access, name string, version int) (*who.Reader, *domain.File, domain.Version, error) {
	none := domain.Version{}
	id, path, err := named(name)
	if err != nil {
		return nil, nil, none, err
	}
	if version < 0 {
		return nil, nil, none, httpx.Invalid("version")
	}
	rd, err := a.Read(r.Context(), who.Opening{Route: r.Pattern, File: id, Path: path, Query: "sql"})
	if err != nil {
		return nil, nil, none, err
	}
	st, err := rd.State(r.Context())
	if err != nil {
		return nil, nil, none, err
	}
	f := st.Files[id]
	if path != "" {
		f = st.At(path)
	}
	if f == nil || f.DeletedAt != nil {
		return nil, nil, none, noFile()
	}
	if f.Kind != domain.KindTable {
		return nil, nil, none, refused("not_a_table")
	}
	version = cmp.Or(version, f.Newest())
	for _, v := range f.Versions {
		if v.N == version {
			if v.Size > h.TableBytes() {
				return nil, nil, none, errs.New("file_too_large")
			}
			return rd, f, v, nil
		}
	}
	return nil, nil, none, noFile()
}

// caller is whose share of the memory a statement takes: the user's, with whatever key, and also when an application
// asks for the user. That user is a known one, so an application cannot make up callers. Only a key that asks for
// nobody is a caller itself.
func caller(ctx context.Context) string {
	c := credential.From(ctx)
	return cmp.Or(c.User, c.Key)
}

// load decrypts a version into memory. Who gets the file closes it.
func (h *Handlers) load(ctx context.Context, rd *who.Reader, f *domain.File, v domain.Version) (*sqlbox.File, error) {
	body, _, err := rd.Open(ctx, f.ID, v.N)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	return sqlbox.Load(body, v.Size)
}

// enter resolves the space of the request, and then lets the caller in with one more statement.
func (h *Handlers) enter(r *http.Request) (who.Access, *place, error) {
	ctx := r.Context()
	a, err := h.Gate.Resolve(ctx, credential.From(ctx), r.PathValue("space"), true)
	if err != nil {
		return a, nil, err
	}
	p, err := h.room.enter(caller(ctx))
	return a, p, err
}

// reading opens the version that a request names, runs f on it and leaves nothing of it. p gets the memory for it and
// for more bytes; f may keep a part of that for the answer.
func (h *Handlers) reading(r *http.Request, a who.Access, p *place, name string, version int, more int64, f func(ctx context.Context, v int, d *sqlbox.DB) (finish func() error, err error)) error {
	ctx := r.Context()
	rd, file, v, err := h.table(r, a, name, version)
	if err != nil {
		return err
	}
	if err := h.take(ctx, p, sqlbox.ReadNeed(v.Size)+more); err != nil {
		return err
	}
	finish, err := func() (func() error, error) {
		t, err := h.load(ctx, rd, file, v)
		if err != nil {
			return nil, err
		}
		defer t.Close()
		if h.opened != nil {
			h.opened()
		}
		within, stop := sqlbox.Within(ctx, h.QueryTime())
		defer stop()
		d, err := sqlbox.OpenRead(within, t)
		if err != nil {
			return nil, err
		}
		defer d.Close()
		return f(within, v.N, d)
	}()
	if err != nil {
		return err
	}
	return finish()
}

func (h *Handlers) query(w http.ResponseWriter, r *http.Request) error {
	a, p, err := h.enter(r)
	if err != nil {
		return err
	}
	defer p.end()
	body, err := h.read(w, r, p, maxQuery, false)
	if err != nil {
		return err
	}
	file, version := "", 0
	if err := decode(body, map[string]field{"file": text(&file), "version": number(&version), "sql": skip, "params": skip}); err != nil {
		return err
	}
	return h.reading(r, a, p, file, version, bodyNeed(len(body), 1), func(ctx context.Context, v int, d *sqlbox.DB) (func() error, error) {
		var s sqlbox.Stmt
		if err := decode(body, map[string]field{"file": skip, "version": skip, "sql": text(&s.SQL), "params": params(&s.Params)}); err != nil {
			return nil, err
		}
		if s.SQL == "" {
			return nil, httpx.Invalid("sql")
		}
		a, err := d.Query(ctx, s)
		body, s = nil, sqlbox.Stmt{}
		p.body.end()
		if err != nil {
			return nil, err
		}
		return func() error {
			defer a.Rows.Close()
			// The file is gone; only the answer still takes room, for as long as the caller takes to read it.
			p.keep(a.Rows.Size())
			return write(w, a, v)
		}, nil
	})
}

// stall is how long a caller may take nothing of an answer before it is broken off.
const stall = 2 * time.Minute

// write sends an answer without making a copy of its rows.
func write(w http.ResponseWriter, a sqlbox.Answer, version int) error {
	columns, err := json.Marshal(a.Columns)
	if err != nil {
		return err
	}
	head := `{"columns":` + string(columns) + `,"rows":`
	tail := `,"truncated":` + strconv.FormatBool(a.Truncated) + `,"version":` + strconv.Itoa(version) + "}"
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.FormatInt(int64(len(head))+a.Rows.Size()+int64(len(tail)), 10))
	w.WriteHeader(http.StatusOK)
	// From here on nothing can be said any more: a caller that is gone is gone.
	control, rows := http.NewResponseController(w), io.MultiReader(strings.NewReader(head), a.Rows.Reader(), strings.NewReader(tail))
	part := make([]byte, 64<<10)
	for {
		n, err := rows.Read(part)
		if n > 0 {
			_ = control.SetWriteDeadline(time.Now().Add(stall)) // the connection's own clock, not the gate's
			if _, err := w.Write(part[:n]); err != nil {
				return nil
			}
		}
		if err != nil {
			return nil
		}
	}
}

func (h *Handlers) schema(w http.ResponseWriter, r *http.Request) error {
	version := 0
	if v := r.URL.Query().Get("version"); v != "" {
		n, err := strconv.ParseUint(v, 10, 31)
		if err != nil || n == 0 {
			return httpx.Invalid("version")
		}
		version = int(n)
	}
	a, p, err := h.enter(r)
	if err != nil {
		return err
	}
	defer p.end()
	return h.reading(r, a, p, r.URL.Query().Get("file"), version, 0, func(ctx context.Context, _ int, d *sqlbox.DB) (func() error, error) {
		s, err := d.Schema(ctx)
		return func() error { return httpx.JSON(w, http.StatusOK, s) }, err
	})
}

// change is a table file after its statements ran.
type change struct {
	file    *sqlbox.File
	rows    int64
	refs    []domain.Ref // that are in this space
	outside []string     // and those that say they are in another
}

// The most references that the columns of a file may state, and of them into other spaces: each of those is an
// opening of another space, for the writer and later for every reader.
const (
	maxRefs    = 10_000
	maxOutside = 100
)

// run runs the statements on t, reads what its columns refer to, and leaves t ready to be committed.
func (h *Handlers) run(ctx context.Context, wr *who.Writer, t *sqlbox.File, list []sqlbox.Stmt) (change, error) {
	st, err := wr.State(ctx)
	if err != nil {
		return change{}, err
	}
	within, stop := sqlbox.Within(ctx, h.ExecTime())
	defer stop()
	d, err := sqlbox.OpenWrite(within, t, h.TableBytes())
	if err != nil {
		return change{}, err
	}
	defer d.Close()
	out := change{file: t}
	if out.rows, err = d.Exec(within, list); err != nil {
		return change{}, err
	}
	outside := map[string]bool{}
	names, err := d.Refs(within, maxRefs, func(v string) bool {
		to, file, version, elsewhere := domain.Remote(v)
		if elsewhere && to != wr.Owner() {
			if len(outside) < maxOutside && !outside[v] {
				outside[v] = true
				out.outside = append(out.outside, v)
			}
			return false
		}
		if elsewhere {
			v = file
		}
		f := st.Files[v]
		return f != nil && f.DeletedAt == nil && (version == 0 || slices.ContainsFunc(f.Versions, func(x domain.Version) bool { return x.N == version }))
	})
	if err != nil {
		return change{}, err
	}
	seen := map[string]bool{}
	for _, v := range names {
		if _, file, _, ok := domain.Remote(v); ok {
			v = file
		}
		if !seen[v] {
			seen[v] = true
			out.refs = append(out.refs, domain.Ref{How: domain.RefStated, To: v})
		}
	}
	return out, nil
}

// commit writes the file as a new version. What a column names and the writer may not read, or what is not there, is
// left out and not told: a table may hold any text, and an error would say what is in a space.
func (h *Handlers) commit(r *http.Request, wr *who.Writer, c change, put space.Change, opts ...space.Option) (uint64, []domain.Result, error) {
	ctx := r.Context()
	elsewhere := h.Gate.Elsewhere(credential.From(ctx), r.Pattern)
	var outside []domain.Ref
	for _, v := range c.outside {
		to, file, version, _ := domain.Remote(v)
		f, _, _, err := elsewhere.File(ctx, to, file, version)
		if err != nil {
			return 0, nil, err
		}
		if f != nil {
			outside = append(outside, domain.Ref{How: domain.RefStated, To: v})
		}
	}
	put.Op, put.Size = domain.OpPut, c.file.Size()
	for try := 0; ; try++ {
		st, err := wr.State(ctx)
		if err != nil {
			return 0, nil, err
		}
		put.StatedRefs = append([]domain.Ref{}, outside...)
		for _, ref := range c.refs {
			if f := st.Files[ref.To]; f != nil && f.DeletedAt == nil && len(put.StatedRefs) < maxRefs {
				put.StatedRefs = append(put.StatedRefs, ref)
			}
		}
		put.Body = c.file.Reader()
		n, results, err := wr.Commit(ctx, []space.Change{put}, opts...)
		// A file that a column names can go to the trash in this very moment.
		if errs.Is(err, "invalid_request") && try < 2 {
			continue
		}
		return n, results, err
	}
}

// writing is what a change begins with: the right to write, one more statement of the caller, and the bytes of the
// body, which are not decoded yet.
func (h *Handlers) writing(w http.ResponseWriter, r *http.Request) (a who.Access, wr *who.Writer, p *place, body []byte, err error) {
	if t := takenBefore(r); t != nil {
		return t.a, t.wr, t.p, t.body, nil
	}
	if a, p, err = h.enter(r); err != nil {
		return a, nil, nil, nil, err
	}
	if wr, err = a.Write(); err == nil {
		body, err = h.read(w, r, p, maxExec, false)
	}
	if err != nil {
		p.end()
		return a, nil, nil, nil, err
	}
	return a, wr, p, body, nil
}

func (h *Handlers) exec(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	key, err := idemKey(r)
	if err != nil {
		return err
	}
	a, wr, p, body, err := h.writing(w, r)
	if err != nil {
		return err
	}
	defer p.end()
	file, base := "", 0
	if err := decode(body, map[string]field{"file": text(&file), "base": number(&base), "statements": skip}); err != nil {
		return err
	}
	if base < 1 {
		return httpx.Invalid("base")
	}
	rd, f, v, err := h.table(r, a, file, 0)
	if err != nil {
		return err
	}
	var opts []space.Option
	if key != "" {
		request := asked(r, body)
		n, results, done, err := wr.Repeated(ctx, key, request)
		if err != nil {
			return err
		}
		if done {
			// How many rows it changed is in no commit.
			return httpx.JSON(w, http.StatusOK, map[string]any{"version": results[0].Version, "commit": n, "changed": nil})
		}
		opts = append(opts, space.IdempotentAs(key, request))
	}
	if v.N != base {
		return errs.New("version_conflict", map[string]any{"version": v.N})
	}
	if err := h.take(ctx, p, sqlbox.WriteNeed(v.Size)+bodyNeed(len(body), sqlbox.MaxStatements)); err != nil {
		return err
	}
	var list []sqlbox.Stmt
	if err := decode(body, map[string]field{"file": skip, "base": skip, "statements": statements(&list)}); err != nil {
		return err
	}
	if len(list) == 0 {
		return httpx.Invalid("statements")
	}
	t, err := h.load(ctx, rd, f, v)
	if err != nil {
		return err
	}
	defer t.Close()
	c, err := h.run(ctx, wr, t, list)
	if err != nil {
		return err
	}
	n, results, err := h.commit(r, wr, c, space.Change{FileID: f.ID, Path: f.Path, Base: base}, opts...)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"version": results[0].Version, "commit": n, "changed": c.rows})
}

func (h *Handlers) create(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	key, err := idemKey(r)
	if err != nil {
		return err
	}
	_, wr, p, body, err := h.writing(w, r)
	if err != nil {
		return err
	}
	defer p.end()
	path := ""
	if err := decode(body, map[string]field{"path": text(&path), "statements": skip}); err != nil {
		return err
	}
	if path == "" {
		return httpx.Invalid("path")
	}
	st, err := wr.State(ctx)
	if err != nil {
		return err
	}
	// Asked after the state was read: a repeat that finds its path taken by the first request finds its key too.
	var opts []space.Option
	if key != "" {
		request := asked(r, body)
		n, results, done, err := wr.Repeated(ctx, key, request)
		if err != nil {
			return err
		}
		if done {
			return h.created(w, r, wr, n, results[0])
		}
		opts = append(opts, space.IdempotentAs(key, request))
	}
	if f := st.At(path); f != nil {
		return errs.New("version_conflict", map[string]any{"version": f.Newest()})
	}
	if err := h.take(ctx, p, sqlbox.WriteNeed(0)+bodyNeed(len(body), sqlbox.MaxStatements)); err != nil {
		return err
	}
	var list []sqlbox.Stmt
	if err := decode(body, map[string]field{"path": skip, "statements": statements(&list)}); err != nil {
		return err
	}
	t := sqlbox.New()
	defer t.Close()
	c, err := h.run(ctx, wr, t, list)
	if err != nil {
		return err
	}
	n, results, err := h.commit(r, wr, c, space.Change{Path: path, Kind: domain.KindTable}, opts...)
	if err != nil {
		return err
	}
	return h.created(w, r, wr, n, results[0])
}

// created answers with the file that a request made, or that an earlier one with the same key did, as the space has
// it now.
func (h *Handlers) created(w http.ResponseWriter, r *http.Request, wr *who.Writer, commit uint64, made domain.Result) error {
	st, err := wr.State(r.Context())
	if err != nil {
		return err
	}
	f := st.Files[made.File]
	if f == nil || f.DeletedAt != nil {
		return noFile() // it was removed since
	}
	return httpx.JSON(w, http.StatusCreated, map[string]any{"commit": commit, "file": show.Of(f, made.Version)})
}
