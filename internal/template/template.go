// Package template makes the files that a template's steps ask for, and says beforehand whether it can. It decides nothing about who may do what, and it opens no space.
package template

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
)

const (
	// tableBytes is what the tables of one version may take together. A space is made while its owner waits.
	tableBytes = 4 << 20
	// checkTime is what the tables of a version may take together when it is stored.
	checkTime = 2 * time.Second
	// tick is the time that a thousand of SQLite's instructions count for while a template is stored: what is measured
	// there is work, so that a loaded machine refuses no good template.
	tick = 20 * time.Microsecond
	// slower is how many times that they may take when a space is made, so that a slow moment does not keep a user out.
	slower = 5
	// patience is how long one waits for the tables of others before being told that there is no room.
	patience = 10 * time.Second
)

// Maker makes files from steps. Its fields are set once, before the first use.
type Maker struct {
	// ExecTime is muninn.sql.exec_ms, TableBytes muninn.table.max_mb in bytes.
	ExecTime   func() time.Duration
	TableBytes func() int64
	Limits     func(shared bool) space.Limits
	Clock      clock.Clock
	// Learn gives the installation's embedding name and the dimension of its vectors, by one call. nil is no name.
	Learn func(context.Context) (name string, dimension int, err error)
	// Room gives the share of one version in the memory of the process, where that is shared. nil is no share: then
	// only the turn of the tables bounds them.
	Room func() Share

	patience, checkTime time.Duration                   // 0 means those above
	worked              func(ticks int64) time.Duration // nil means tick for each
	queue               queue
}

func or(set, usual time.Duration) time.Duration {
	if set == 0 {
		return usual
	}
	return set
}

// Share is the memory of the tables of one version. Their files are held until the version is in the space, and so is
// their memory. It is used by one goroutine.
type Share interface {
	// Take waits for need bytes for the next step, beside held bytes of the files that are there.
	Take(ctx context.Context, need, held int64) error
	// Keep lowers the share to what the files take now, and 0 gives all back.
	Keep(held int64)
}

// files is what the tables of one version take.
type files struct {
	share Share // nil means no share
	size  int64
}

// room waits for what a step takes beside the files of the earlier ones. done counts the file that the step made, of so
// many bytes, or 0 for none; it gives what takes that file out again.
func (v *files) room(ctx context.Context, need int64) (done func(size int64) (drop func()), err error) {
	if v.share != nil {
		if err := v.share.Take(ctx, need, v.size); err != nil {
			return nil, err
		}
	}
	return func(size int64) func() {
		v.add(size)
		return func() { v.add(-size) }
	}, nil
}

func (v *files) add(size int64) {
	v.size += size
	if v.share != nil {
		v.share.Keep(v.size)
	}
}

// making is one version that is made for one space, or tried.
type making struct {
	m   *Maker
	of  string // the template; empty while it is tried
	age uint64
	// all is the time that its tables have together, left what is still there of it.
	all, left time.Duration
	// byWork says that left goes by the work that SQLite does and not by the clock.
	byWork bool
}

func (m *Maker) begin(of string, all time.Duration) *making {
	return &making{m: m, of: of, age: m.queue.begin(), all: all, left: all}
}

func timeOver() error { return errs.New("sql_timeout") }

// bound gives one run of statements its share of what is left, and says afterwards what it took of it. By the clock
// that is what took says; by work, the clock only ends what SQLite's count does not see.
func (k *making) bound(ctx context.Context) (context.Context, func(took time.Duration), func()) {
	if !k.byWork {
		ctx, stop := sqlbox.Within(ctx, min(k.left, k.m.ExecTime()))
		return ctx, func(took time.Duration) { k.left -= took }, stop
	}
	ctx, stop := sqlbox.Within(ctx, k.m.ExecTime())
	ctx, done, end := sqlbox.Counted(ctx, int64(min(k.left, k.m.ExecTime())/tick))
	worked := k.m.worked
	if worked == nil {
		worked = func(ticks int64) time.Duration { return time.Duration(ticks) * tick }
	}
	return ctx, func(time.Duration) { k.left -= worked(done()) }, func() { end(); stop() }
}

// table runs the statements on an empty file of at most most bytes. Who gets the file closes it.
func (k *making) table(ctx context.Context, statements []string, most int64, check bool) (*sqlbox.File, error) {
	m := k.m
	if k.left <= 0 {
		return nil, timeOver()
	}
	if err := m.queue.enter(ctx, k.of, k.age, or(m.patience, patience)); err != nil {
		return nil, err
	}
	began := m.Clock.Now()
	defer func() { m.queue.leave(m.Clock.Now().Sub(began)) }()
	ctx, spent, stop := k.bound(ctx)
	defer func() {
		spent(m.Clock.Now().Sub(began))
		stop()
	}()
	f := sqlbox.New()
	err := func() error {
		d, err := sqlbox.OpenMaking(ctx, f, most)
		if err != nil {
			return err
		}
		defer d.Close()
		list := make([]sqlbox.Stmt, len(statements))
		for i, s := range statements {
			list[i].SQL = s
		}
		if _, err := d.Exec(ctx, list); err != nil {
			return err
		}
		if check {
			return d.Check(ctx)
		}
		return nil
	}()
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func plain(kind string, body []byte) space.Made {
	return space.Made{Kind: kind, Body: func() io.Reader { return bytes.NewReader(body) }, Size: int64(len(body)), Close: func() {}}
}

// Version gives what makes the files of a template's steps for one space, and what runs its sql steps. The statements
// are run again for each space, in the same bounds and under the same rules as when the template was stored, with slower
// times the time for all of them. What it gives is used by one goroutine, for one version.
func (m *Maker) Version(of string) (func(context.Context, domain.Step) (space.Made, error), space.Alter) {
	k, held := m.begin(of, slower*or(m.checkTime, checkTime)), &files{}
	if m.Room != nil {
		held.share = m.Room()
	}
	file := func(ctx context.Context, s domain.Step) (space.Made, error) { return k.file(ctx, s, held) }
	return file, m.altering(of, held)
}

func (k *making) file(ctx context.Context, s domain.Step, held *files) (space.Made, error) {
	if s.Step != domain.StepTable {
		return k.m.small(s)
	}
	most := min(tableBytes, k.m.TableBytes())
	done, err := held.room(ctx, sqlbox.WriteNeed(most))
	if err != nil {
		return space.Made{}, err
	}
	var drop func()
	defer func() { // also after a panic: else the share, or the turn, stays taken
		if drop == nil {
			done(0)
		}
	}()
	f, err := k.table(ctx, s.Statements, most, false)
	if err != nil {
		return space.Made{}, err
	}
	drop = done(f.Size())
	return space.Made{Kind: domain.KindTable, Body: f.Reader, Size: f.Size(), Close: func() { f.Close(); drop() }}, nil
}

// small makes what takes no time.
func (m *Maker) small(s domain.Step) (space.Made, error) {
	switch s.Step {
	case domain.StepNote:
		return plain(domain.KindNote, []byte(s.Text)), nil
	case domain.StepFolder:
		return plain(domain.KindBlob, nil), nil
	case domain.StepCollection:
		c := vec.New(s.Dimension, s.Distance, m.Clock.Now())
		if s.Embed {
			if s.EmbedName == "" {
				return space.Made{}, errs.New("embed_unavailable") // it was never learned
			}
			c = c.Embedding(s.EmbedName)
		}
		b, err := c.Encode()
		return plain(domain.KindVectors, b), err
	}
	return space.Made{}, errs.New("internal_error")
}

func (m *Maker) altering(of string, held *files) space.Alter {
	k := m.begin(of, slower*or(m.checkTime, checkTime))
	return func(ctx context.Context, s domain.Step, body io.Reader, size int64) (*space.Made, error) {
		if size > m.TableBytes() {
			return nil, errs.New("file_too_large")
		}
		// Before the table is read: it is in memory from then on.
		took, err := held.room(ctx, sqlbox.WriteNeed(size))
		if err != nil {
			return nil, err
		}
		var drop func()
		defer func() { // also after a panic: else the share, or the turn, stays taken
			if drop == nil {
				took(0)
			}
		}()
		f, err := sqlbox.Load(body, size)
		if err != nil {
			return nil, err
		}
		done, err := k.alter(ctx, f, s, m.TableBytes())
		if err != nil || !done {
			f.Close()
			return nil, err
		}
		drop = took(f.Size())
		return &space.Made{Kind: domain.KindTable, Body: f.Reader, Size: f.Size(), Close: func() { f.Close(); drop() }}, nil
	}
}

// alter runs one sql step on the file. It says whether the statements ran.
func (k *making) alter(ctx context.Context, f *sqlbox.File, s domain.Step, most int64) (bool, error) {
	m := k.m
	if k.left <= 0 {
		return false, timeOver()
	}
	if err := m.queue.enter(ctx, k.of, k.age, or(m.patience, patience)); err != nil {
		return false, err
	}
	began := m.Clock.Now()
	defer func() { m.queue.leave(m.Clock.Now().Sub(began)) }()
	ctx, spent, stop := k.bound(ctx)
	defer func() {
		spent(m.Clock.Now().Sub(began))
		stop()
	}()
	// The file's own rules and the unless, with a connection that changes nothing.
	skip, err := func() (bool, error) {
		d, err := sqlbox.OpenRead(ctx, f)
		if err != nil {
			return false, err
		}
		defer d.Close()
		rules, err := d.Query(ctx, sqlbox.Stmt{SQL: "SELECT sql FROM sqlite_schema WHERE sql IS NOT NULL"})
		if err != nil {
			return false, err
		}
		defer rules.Rows.Close()
		var texts [][]string
		if err := json.NewDecoder(rules.Rows.Reader()).Decode(&texts); err != nil || rules.Truncated {
			return false, errs.New("sql_refused", map[string]any{"reason": "schema_too_large"})
		}
		for _, row := range texts {
			if domain.Replaces(domain.Words(row[0])) {
				return false, errs.New("sql_refused", map[string]any{"reason": "replaces_rows"})
			}
		}
		if s.Unless == "" {
			return false, nil
		}
		got, err := d.Query(ctx, sqlbox.Stmt{SQL: s.Unless})
		if err != nil {
			return false, err
		}
		defer got.Rows.Close()
		return got.Rows.Size() > int64(len("[]")), nil
	}()
	if err != nil || skip {
		return false, err
	}
	d, err := sqlbox.OpenAdding(ctx, f, most)
	if err != nil {
		return false, err
	}
	defer d.Close()
	list := make([]sqlbox.Stmt, len(s.Statements))
	for i, text := range s.Statements {
		list[i].SQL = text
		if table := domain.CommandTarget(text); table != "" {
			if is, err := d.FullText(ctx, table); err != nil || is {
				return false, cmp.Or(err, error(errs.New("sql_refused", map[string]any{"reason": "full_text_command", "statement": i})))
			}
		}
	}
	// No table of the file may have fewer rows afterwards. That does not see a row that is replaced by another, which
	// the look for REPLACE above refuses.
	before, err := d.Counts(ctx)
	if err != nil {
		return false, err
	}
	if _, err = d.Exec(ctx, list); err != nil {
		return false, err
	}
	after, err := d.Counts(ctx)
	if err != nil {
		return false, err
	}
	for table, rows := range before {
		if after[table] < rows {
			return false, errs.New("sql_refused", map[string]any{"reason": "rows_removed"})
		}
	}
	return true, nil
}

// Schema says what the table that these statements make holds, by making it.
func (m *Maker) Schema(ctx context.Context, statements []string) (sqlbox.Schema, error) {
	var none sqlbox.Schema
	allowed := or(m.checkTime, checkTime)
	try := m.begin("", allowed)
	f, err := try.table(ctx, statements, min(tableBytes, m.TableBytes()), true)
	if err != nil {
		return none, err
	}
	defer f.Close()
	within, stop := sqlbox.Within(ctx, allowed)
	defer stop()
	d, err := sqlbox.OpenRead(within, f)
	if err != nil {
		return none, err
	}
	defer d.Close()
	return d.Schema(within)
}

// Check refuses steps that a space could not be made from, or that would put into it what no caller may: before they
// are stored, since later there is only the user of the space to be told. A collection whose vectors Muninn makes gets
// its name and dimension here, in steps itself: the making of a space asks nobody.
func (m *Maker) Check(ctx context.Context, use string, steps []domain.Step) error {
	if err := domain.CheckSteps(steps); err != nil {
		return err
	}
	for i, s := range steps {
		if s.Step == domain.StepSQL || s.Step == domain.StepMove {
			return domain.StepError(i, "step") // version 1 makes, there is nothing to change
		}
	}
	if err := m.learn(ctx, steps); err != nil {
		return err
	}
	limits := m.Limits(use == domain.ForShared)
	left, all := min(tableBytes, m.TableBytes()), int64(0)
	try := m.begin("", min(or(m.checkTime, checkTime), m.ExecTime()/slower))
	try.byWork = true
	for i, s := range steps {
		var size int64
		switch {
		case s.Step == domain.StepTable:
			f, err := try.table(ctx, s.Statements, left, true)
			if err == nil {
				size = f.Size()
				f.Close()
				if try.left < 0 {
					err = timeOver() // it came to its end, and all of them together took too long
				}
			}
			if err != nil {
				return try.refusal(i, err)
			}
			left -= size
		default:
			made, err := m.small(s)
			if err != nil {
				return err
			}
			size = made.Size
			made.Close()
		}
		if size > limits.FileBytes {
			return domain.StepError(i, "file_too_large")
		}
		if all += size; all > limits.SpaceBytes {
			return domain.StepError(i, "space_full")
		}
	}
	return nil
}

// learn gives the collections whose vectors Muninn makes their name and dimension, in steps itself.
func (m *Maker) learn(ctx context.Context, steps []domain.Step) error {
	learned := domain.Step{}
	for i, s := range steps {
		if !s.Embed {
			continue
		}
		if learned.Dimension == 0 {
			if m.Learn == nil {
				return errs.New("embed_unavailable", map[string]any{"step": i})
			}
			var err error
			if learned.EmbedName, learned.Dimension, err = m.Learn(ctx); errs.Is(err, "embed_unavailable") {
				return errs.New("embed_unavailable", map[string]any{"step": i})
			} else if err != nil {
				return err
			}
		}
		steps[i].EmbedName, steps[i].Dimension = learned.EmbedName, learned.Dimension
	}
	return nil
}

// CheckNext refuses the steps of a later version that could not bring up a space that has what the earlier ones made:
// the tables are made again from them, and the new statements run on those. must says that this is a space which has
// not had what the steps do, so that each sql step has to run: one whose unless gives a row there would never run, and
// its statements would never have been looked at.
func (m *Maker) CheckNext(ctx context.Context, earlier [][]domain.Step, steps []domain.Step, must bool) error {
	if err := domain.CheckSteps(steps); err != nil {
		return err
	}
	if err := m.learn(ctx, steps); err != nil {
		return err
	}
	tables := map[string]*sqlbox.File{} // by path in small letters
	defer func() {
		for _, f := range tables {
			f.Close()
		}
	}()
	most := min(tableBytes, m.TableBytes())
	k := m.begin("", slower*or(m.checkTime, checkTime))
	k.byWork = true
	run := func(i int, s domain.Step) error {
		p := strings.ToLower(s.Path)
		switch s.Step {
		case domain.StepTable:
			if tables[p] != nil {
				return nil
			}
			f, err := k.table(ctx, s.Statements, most, true)
			if err != nil {
				return k.refusal(i, err)
			}
			tables[p] = f
		case domain.StepSQL:
			f := tables[p]
			if f == nil {
				return domain.StepError(i, "no_table_file")
			}
			ran, err := k.alter(ctx, f, s, most)
			if err != nil {
				return k.refusal(i, err)
			}
			if must && i >= 0 && !ran {
				return domain.StepError(i, "unless_already_true")
			}
		case domain.StepMove:
			from, to := strings.ToLower(s.From), strings.ToLower(s.To)
			for at, f := range tables {
				if at == from || strings.HasPrefix(at, from+"/") {
					delete(tables, at)
					tables[to+at[len(from):]] = f
				}
			}
		}
		return nil
	}
	for _, version := range earlier {
		for _, s := range version {
			if err := run(-1, s); err != nil {
				return err
			}
		}
	}
	for i, s := range steps {
		if err := run(i, s); err != nil {
			return err
		}
	}
	return nil
}

// refusal says which step a table is refused for: the word is the reason of sql_refused, or the code of another
// refusal. What is no fault of the template stays what it is.
func (k *making) refusal(step int, err error) error {
	var e *errs.Error
	if !errors.As(err, &e) {
		return err
	}
	out := domain.StepError(step, e.Code)
	switch e.Code {
	case "sql_refused":
		out.Details["reason"] = e.Details["reason"]
		if n, ok := e.Details["statement"]; ok {
			out.Details["statement"] = n
		}
	case "sql_timeout":
		out.Details["took_ms"], out.Details["max_ms"] = (k.all - k.left).Milliseconds(), k.all.Milliseconds()
	case "file_too_large":
	default:
		return err
	}
	return out
}
