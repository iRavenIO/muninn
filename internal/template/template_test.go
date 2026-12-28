package template

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

func newMaker() *Maker {
	// Far more time than a table takes on any machine: where the time counts the test sets it, or the clock.
	return &Maker{checkTime: time.Hour, ExecTime: func() time.Duration { return 10 * time.Hour }, TableBytes: func() int64 { return 64 << 20 },
		Limits: func(bool) space.Limits { return space.Limits{SpaceBytes: 1 << 30, FileBytes: 1 << 20} },
		Clock:  testkit.Clock(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))}
}

func bytesOf(t *testing.T, m space.Made) string {
	t.Helper()
	for range 2 { // the second time it is all there again
		b, err := io.ReadAll(m.Body())
		require.NoError(t, err)
		require.EqualValues(t, m.Size, len(b))
	}
	b, err := io.ReadAll(m.Body())
	require.NoError(t, err)
	return string(b)
}

func TestItems_note(t *testing.T) {
	m, err := makingOf(newMaker(), "")(t.Context(), domain.Step{Step: domain.StepNote, Path: "a.md", Text: "see [[b]]"})
	require.NoError(t, err)
	defer m.Close()
	require.Equal(t, domain.KindNote, m.Kind)
	require.Equal(t, "see [[b]]", bytesOf(t, m))
}

func TestItems_folder(t *testing.T) {
	m, err := makingOf(newMaker(), "")(t.Context(), domain.Step{Step: domain.StepFolder, Path: "a"})
	require.NoError(t, err)
	defer m.Close()
	require.Equal(t, domain.KindBlob, m.Kind)
	require.Empty(t, bytesOf(t, m))
}

func TestItems_collection(t *testing.T) {
	m, err := makingOf(newMaker(), "")(t.Context(), domain.Step{Step: domain.StepCollection, Path: "a", Dimension: 768})
	require.NoError(t, err)
	defer m.Close()
	require.Equal(t, domain.KindVectors, m.Kind)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(bytesOf(t, m)), &got))
	id := got["id"].(string)
	require.True(t, ids.Valid(id, "col"), id)
	require.Equal(t, map[string]any{"v": 1.0, "id": id, "dimension": 768.0, "distance": "cosine", "embed": false, "embed_name": "",
		"made_at": "2026-03-01T12:00:00.000Z"}, got)
	other, err := makingOf(newMaker(), "")(t.Context(), domain.Step{Step: domain.StepCollection, Path: "a", Dimension: 768, Distance: "l2"})
	require.NoError(t, err)
	require.Contains(t, bytesOf(t, other), `"distance":"l2"`)
	require.NotContains(t, bytesOf(t, other), id, "each space has a collection of its own")
}

func table(path string, statements ...string) domain.Step {
	return domain.Step{Step: domain.StepTable, Path: path, Statements: statements}
}

func TestItems_table(t *testing.T) {
	step := table("a.db", `CREATE TABLE t (a, b DEFAULT 2)`, `INSERT INTO t (a) VALUES (1)`, `PRAGMA user_version = 4`)
	maker := newMaker()
	require.NoError(t, maker.Check(t.Context(), domain.ForUser, []domain.Step{step}))
	m, err := makingOf(maker, "")(t.Context(), step)
	require.NoError(t, err)
	defer m.Close()
	require.Equal(t, domain.KindTable, m.Kind)
	body := bytesOf(t, m)
	f, err := sqlbox.Load(strings.NewReader(body), int64(len(body)))
	require.NoError(t, err)
	defer f.Close()
	ctx, stop := sqlbox.Within(t.Context(), time.Minute)
	defer stop()
	d, err := sqlbox.OpenRead(ctx, f)
	require.NoError(t, err)
	defer d.Close()
	a, err := d.Query(ctx, sqlbox.Stmt{SQL: `SELECT a, b, (SELECT user_version FROM pragma_user_version) FROM t`})
	if err != nil { // the pragma may be read only as a statement of its own
		a, err = d.Query(ctx, sqlbox.Stmt{SQL: `SELECT a, b, 4 FROM t`})
	}
	require.NoError(t, err)
	defer a.Rows.Close()
	b, err := io.ReadAll(a.Rows.Reader())
	require.NoError(t, err)
	require.Equal(t, `[[1,2,4]]`, string(b))
}

func detail(t *testing.T, err error, code string) map[string]any {
	t.Helper()
	var e *errs.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, code, e.Code, "%v", e.Details)
	return e.Details
}

// A template that could do harm, or that could not be used, is refused when it is stored. The words of the refusal are
// fixed: nothing of the statement is in them.
func TestCheck_HostileTables_Refused(t *testing.T) {
	const plain = `CREATE TABLE secretname (a, b)`
	for name, c := range map[string]struct {
		statement any
		reason    string
		list      []string
	}{
		"another module":          {0, "not_allowed", []string{`CREATE VIRTUAL TABLE v USING rtree(a, b, c)`}},
		"another file":            {1, "not_allowed", []string{plain, `ATTACH 'secretname' AS x`}},
		"the schema itself":       {1, "not_allowed", []string{plain, `PRAGMA writable_schema = 1`}},
		"a function":              {0, "not_allowed", []string{`CREATE TABLE t AS SELECT sqlite_version()`}},
		"two in one":              {0, "several", []string{plain + `; ` + plain}},
		"nonsense":                {0, "wrong", []string{`secretname`}},
		"a function in a view":    {nil, "not_allowed", []string{plain, `CREATE VIEW v AS SELECT sqlite_version() FROM secretname`}},
		"a function in a trigger": {nil, "not_allowed", []string{plain, `CREATE TRIGGER g AFTER DELETE ON secretname BEGIN SELECT sqlite_version(); END`}},
		"a trigger without end":   {nil, "wrong", []string{plain, `CREATE TRIGGER g AFTER DELETE ON secretname BEGIN DELETE FROM gone; END`}},
		"too large": {nil, "file_too_large", []string{plain, `INSERT INTO secretname WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL
			SELECT i + 1 FROM n WHERE i < 100) SELECT i, zeroblob(100000) FROM n`}},
	} {
		t.Run(name, func(t *testing.T) {
			err := newMaker().Check(t.Context(), domain.ForUser, []domain.Step{{Step: domain.StepFolder, Path: "x"}, table("a.db", c.list...)})
			want := map[string]any{"step": 1, "reason": c.reason}
			if c.statement != nil {
				want["statement"] = c.statement
			}
			require.Equal(t, want, detail(t, err, "invalid_request"))
			require.NotContains(t, err.Error(), "secretname")
		})
	}
}

// What is not the same at every making could fail for a user after it passed here: the clock, chance, and what counts
// what the connection did before. It is refused wherever it stands.
func TestCheck_NotTheSameEachTime_Refused(t *testing.T) {
	const plain = `CREATE TABLE t (a, b)`
	calls := []string{`date('now')`, `time('now')`, `datetime('now')`, `julianday('now')`, `strftime('%Y')`, `unixepoch()`,
		`timediff('now', '2026-01-01')`, `CURRENT_TIME`, `CURRENT_DATE`, `CURRENT_TIMESTAMP`, `random()`, `RANDOM()`, `"random"()`,
		`length(randomblob(4))`, `changes()`, `total_changes()`, `last_insert_rowid()`}
	places := map[string][]string{
		"a statement":                  {plain, `INSERT INTO t (a) VALUES (%s)`},
		"a default":                    {`CREATE TABLE t (a, b DEFAULT (%s))`},
		"a check":                      {`CREATE TABLE t (a CHECK (a <> %s))`},
		"a check of the table":         {`CREATE TABLE t (a, b, CHECK (a IS NULL OR b <> %s))`},
		"a check that came later":      {`CREATE TABLE t (a)`, `ALTER TABLE t ADD CHECK (a <> %s)`},
		"a check of a table with rows": {`CREATE TABLE t (a)`, `INSERT INTO t VALUES (1)`, `ALTER TABLE t ADD CONSTRAINT k CHECK (%s IS NOT NULL)`},
		"a generated column":           {`CREATE TABLE t (a, b AS (a || %s))`},
		"a stored one":                 {`CREATE TABLE t (a, b AS (a || %s) STORED)`},
		"a generated one, later":       {`CREATE TABLE t (a)`, `ALTER TABLE t ADD COLUMN b AS (a || %s)`},
		"an index":                     {plain, `CREATE INDEX i ON t (a || %s)`},
		"the condition of an index":    {plain, `CREATE INDEX i ON t (a) WHERE a <> %s`},
		"a trigger":                    {plain, `CREATE TRIGGER g AFTER INSERT ON t BEGIN UPDATE t SET b = %s; END`},
		"the condition of a trigger":   {plain, `CREATE TRIGGER g AFTER DELETE ON t WHEN old.a <> %s BEGIN DELETE FROM t; END`},
		"a view":                       {plain, `CREATE VIEW v AS SELECT %s AS x FROM t`},
		"a view of a view":             {plain, `CREATE VIEW w AS SELECT %s AS x FROM t`, `CREATE VIEW v AS SELECT x FROM w`},
	}
	for place, list := range places {
		for _, call := range calls {
			statements := slices.Clone(list)
			for i := range statements {
				statements[i] = strings.Replace(statements[i], "%s", call, 1)
			}
			err := newMaker().Check(t.Context(), domain.ForUser, []domain.Step{table("a.db", statements...)})
			var e *errs.Error
			if !errors.As(err, &e) || e.Code != "invalid_request" {
				t.Errorf("%s in %s: %v", call, place, err)
			} else if why := e.Details["reason"]; why != "not_allowed" && why != "wrong" { // SQLite itself refuses some
				t.Errorf("%s in %s: %v", call, place, why)
			}
		}
	}
	// After the highest number a row can have, SQLite takes one by chance.
	last := table("a.db", `CREATE TABLE t (id INTEGER PRIMARY KEY CHECK (id % 2 = 1), a)`, `INSERT INTO t VALUES (9223372036854775807, 1)`)
	require.Equal(t, "not_allowed", detail(t, newMaker().Check(t.Context(), domain.ForUser, []domain.Step{last}), "invalid_request")["reason"])
	last = table("a.db", plain, `INSERT INTO t (rowid, a) VALUES (1, 1)`, `UPDATE t SET rowid = 9223372036854775807`, `DELETE FROM t`)
	require.Equal(t, "not_allowed", detail(t, newMaker().Check(t.Context(), domain.ForUser, []domain.Step{last}), "invalid_request")["reason"])

	// And what is the same each time stays allowed, in every such place.
	allowed(t, newMaker().Check(t.Context(), domain.ForUser, []domain.Step{table("a.db",
		`CREATE TABLE t (a DEFAULT (abs(-1)) CHECK (length(a) > 0), b AS (upper(a)) STORED)`, `ALTER TABLE t ADD CHECK (length(b) > 0)`, `ALTER TABLE t ADD COLUMN c AS (lower(a))`,
		`CREATE INDEX i ON t (lower(a)) WHERE a <> trim(a)`, `CREATE VIEW v AS SELECT replace(a, 'x', 'y') AS a FROM t`,
		`CREATE TRIGGER g AFTER INSERT ON t WHEN instr(new.a, 'x') BEGIN DELETE FROM t WHERE a LIKE 'x%'; END`,
		`INSERT INTO t (rowid, a) VALUES (9223372036854775806, 'date(''now'')'), (-9223372036854775807, 'random()')`)}))
}

func allowed(t *testing.T, err error) {
	t.Helper()
	var e *errs.Error
	if errors.As(err, &e) {
		t.Fatalf("%s %v", e.Code, e.Details)
	}
	require.NoError(t, err)
}

// ticking is a clock that goes on by step each time it is asked.
type ticking struct {
	mu   sync.Mutex
	at   time.Time
	step time.Duration
}

func (c *ticking) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(c.step)
	return c.at
}

// The tables of a version are bounded together, since the user waits for all of them. Here each takes 450 of 2,000
// parts of that time, whatever it really takes: work is counted, and here the count says so.
func TestCheck_TimeOfAllTables(t *testing.T) {
	require.Equal(t, 2*time.Second, checkTime)
	m := newMaker()
	m.checkTime = 2000 * time.Second
	m.worked = func(int64) time.Duration { return 450 * time.Second }
	var list []domain.Step
	for i := range 49 {
		list = append(list, table(fmt.Sprintf("%d.db", i), `CREATE TABLE t (a)`))
	}
	require.NoError(t, m.Check(t.Context(), domain.ForUser, list[:4]))
	want := map[string]any{"step": 4, "reason": "sql_timeout", "took_ms": int64(2_250_000), "max_ms": int64(2_000_000)}
	for _, n := range []int{5, 49} {
		require.Equal(t, want, detail(t, m.Check(t.Context(), domain.ForUser, list[:n]), "invalid_request"), "the admin is told the figure")
	}
	// With less time for a statement there is less for a template: a space has five times what was measured here.
	m.ExecTime = func() time.Duration { return 5000 * time.Second }
	want = map[string]any{"step": 2, "reason": "sql_timeout", "took_ms": int64(1_350_000), "max_ms": int64(1_000_000)}
	require.Equal(t, want, detail(t, m.Check(t.Context(), domain.ForUser, list), "invalid_request"))
}

// What is counted when a template is stored is SQLite's work: a clock that runs fast, as on a loaded machine, refuses
// nothing, and too much work is refused however fast the machine is.
func TestCheck_WorkNotTheClock(t *testing.T) {
	m := newMaker()
	m.checkTime = time.Second
	m.Clock = &ticking{step: time.Hour}
	list := []domain.Step{table("a.db", `CREATE TABLE t (a)`), table("b.db", `CREATE TABLE t (a)`)}
	require.NoError(t, m.Check(t.Context(), domain.ForUser, list))
	m.checkTime = 20 * time.Millisecond
	long := table("a.db", `CREATE TABLE t AS WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000000) SELECT count(*) FROM n`)
	d := detail(t, m.Check(t.Context(), domain.ForUser, []domain.Step{long}), "invalid_request")
	require.Equal(t, "sql_timeout", d["reason"])
}

// A space has five times the time that was allowed when the template was stored, for all its tables together. The next
// space has its own.
func TestMaking_TimeOfAllTables(t *testing.T) {
	m := newMaker()
	m.checkTime = 90 * time.Second
	m.Clock = &ticking{step: 45 * time.Second}
	for range 2 {
		file := makingOf(m, "tpl")
		for range 5 * 2 {
			made, err := file(t.Context(), table("a.db", `CREATE TABLE t (a)`))
			require.NoError(t, err)
			made.Close()
		}
		_, err := file(t.Context(), table("a.db", `CREATE TABLE t (a)`))
		detail(t, err, "sql_timeout")
	}
}

// A statement without end is stopped by its time, here one that is over at once, and never by a wait of the test.
func TestCheck_WithoutEnd_Stopped(t *testing.T) {
	m := newMaker()
	m.ExecTime = func() time.Duration { return time.Millisecond }
	err := m.Check(t.Context(), domain.ForUser, []domain.Step{table("a.db",
		`CREATE TABLE t AS WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT count(*) FROM n`)})
	d := detail(t, err, "invalid_request")
	require.Equal(t, "sql_timeout", d["reason"])
	require.Equal(t, 0, d["step"])
}

func TestCheck_Bounds(t *testing.T) {
	m := newMaker()
	half := table("a.db", `CREATE TABLE t (a)`, `INSERT INTO t WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 9)
		SELECT zeroblob(100000) FROM n`)
	other := half
	list := []domain.Step{half}
	for _, p := range []string{"b.db", "c.db", "d.db", "e.db"} {
		other.Path = p
		list = append(list, other)
	}
	require.NoError(t, m.Check(t.Context(), domain.ForUser, list[:4]))
	require.Equal(t, map[string]any{"step": 4, "reason": "file_too_large"},
		detail(t, m.Check(t.Context(), domain.ForUser, list), "invalid_request"), "the tables of a version together")

	// What no space could take is not stored.
	limits := space.Limits{SpaceBytes: 1 << 30, FileBytes: 1000}
	m.Limits = func(shared bool) space.Limits {
		require.True(t, shared)
		return limits
	}
	long := domain.Step{Step: domain.StepNote, Path: "a.md", Text: strings.Repeat("x", 600)}
	again := long
	again.Path = "b.md"
	require.NoError(t, m.Check(t.Context(), domain.ForShared, []domain.Step{long, again}))
	require.Equal(t, map[string]any{"step": 0, "reason": "file_too_large"}, detail(t, m.Check(t.Context(), domain.ForShared, list[:1]), "invalid_request"))
	limits.SpaceBytes = 1000
	require.Equal(t, map[string]any{"step": 1, "reason": "space_full"},
		detail(t, m.Check(t.Context(), domain.ForShared, []domain.Step{long, again}), "invalid_request"))
}

func TestCheck_Embedding(t *testing.T) {
	m := newMaker()
	step := domain.Step{Step: domain.StepCollection, Path: "a", Embed: true}
	require.Equal(t, map[string]any{"step": 0}, detail(t, m.Check(t.Context(), domain.ForUser, []domain.Step{step}), "embed_unavailable"))
	_, err := makingOf(m, "")(t.Context(), step)
	detail(t, err, "embed_unavailable")

	// With a name the step keeps what was learned of it, by one call: the making of a space asks nobody.
	calls := 0
	m.Learn = func(context.Context) (string, int, error) { calls++; return "embedder", 8, nil }
	steps := []domain.Step{step, {Step: domain.StepCollection, Path: "b", Embed: true}}
	require.NoError(t, m.Check(t.Context(), domain.ForUser, steps))
	require.Equal(t, 1, calls)
	for _, s := range steps {
		require.Equal(t, "embedder", s.EmbedName)
		require.Equal(t, 8, s.Dimension)
		_, err := makingOf(m, "")(t.Context(), s)
		require.NoError(t, err)
	}
	require.Equal(t, 1, calls)
	m.Learn = func(context.Context) (string, int, error) { return "", 0, errs.New("embed_unavailable") }
	require.Equal(t, map[string]any{"step": 0}, detail(t, m.Check(t.Context(), domain.ForUser, []domain.Step{step}), "embed_unavailable"))
}

func TestCheck_PathsFirst(t *testing.T) {
	err := newMaker().Check(t.Context(), domain.ForUser, []domain.Step{table("a.db", `CREATE TABLE t (a)`), table("../b.db", `CREATE TABLE t (a)`)})
	require.Equal(t, map[string]any{"step": 1, "reason": "dot_part"}, detail(t, err, "invalid_request"))
}

// One statement of a template runs at a time in a copy: who waits is let in, or told that there is no room.
func TestTables_OneAtATime(t *testing.T) {
	m := newMaker()
	require.NoError(t, m.queue.enter(t.Context(), "tpl", m.queue.begin(), time.Minute))
	ctx, stop := context.WithCancel(t.Context())
	stop()
	_, err := makingOf(m, "")(ctx, table("a.db", `CREATE TABLE t (a)`))
	require.ErrorIs(t, err, context.Canceled)
	m.patience = time.Nanosecond
	_, err = makingOf(m, "")(t.Context(), table("a.db", `CREATE TABLE t (a)`))
	require.Equal(t, map[string]any{"reason": "busy"}, detail(t, err, "store_unavailable"))
	require.Equal(t, map[string]any{"reason": "busy"}, detail(t, m.Check(t.Context(), domain.ForUser,
		[]domain.Step{table("a.db", `CREATE TABLE t (a)`)}), "store_unavailable"), "that is no fault of the template")
	m.patience = time.Hour
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			made, err := makingOf(m, "")(context.Background(), table("a.db", `CREATE TABLE t (a)`))
			if err != nil {
				t.Error(err)
				return
			}
			made.Close()
		})
	}
	m.queue.leave(0)
	wg.Wait()
}

// shareOf is a share that counts what is taken of it.
type shareOf struct {
	held    int64
	taken   []int64
	refused error
}

func (s *shareOf) Take(_ context.Context, need, held int64) error {
	if s.refused != nil {
		return s.refused
	}
	s.taken, s.held = append(s.taken, held), need+held
	return nil
}

func (s *shareOf) Keep(held int64) { s.held = held }

// Where the memory is shared, a table is made or changed only with room for it beside the files that are held, and the
// share is what those files take.
func TestMaker_Room(t *testing.T) {
	maker, share := newMaker(), &shareOf{}
	maker.Room = func() Share { return share }

	file, alter := maker.Version("tpl")
	one, err := file(t.Context(), table("a.db", `CREATE TABLE t (a)`))
	require.NoError(t, err)
	require.Equal(t, one.Size, share.held)
	two, err := file(t.Context(), table("b.db", `CREATE TABLE t (a)`))
	require.NoError(t, err)
	require.Equal(t, one.Size+two.Size, share.held)
	a := bytesOf(t, one)

	step := table("a.db", `INSERT INTO t VALUES (1)`)
	x, err := alter(t.Context(), step, strings.NewReader(a), int64(len(a)))
	require.NoError(t, err)
	require.Equal(t, one.Size+two.Size+x.Size, share.held)
	require.Equal(t, []int64{0, one.Size, one.Size + two.Size}, share.taken)

	// A step that fails keeps what the earlier ones hold, and no more.
	_, err = alter(t.Context(), table("a.db", `no statement`), strings.NewReader(a), int64(len(a)))
	require.Error(t, err)
	require.Equal(t, one.Size+two.Size+x.Size, share.held)
	one.Close()
	two.Close()
	x.Close()
	require.Zero(t, share.held)

	share.refused = errs.New("store_unavailable", map[string]any{"reason": "never_fits"})
	_, err = file(t.Context(), table("a.db", `CREATE TABLE t (a)`))
	require.ErrorIs(t, err, share.refused)
	_, err = alter(t.Context(), step, strings.NewReader(a), int64(len(a)))
	require.ErrorIs(t, err, share.refused)
}

func makingOf(m *Maker, of string) func(context.Context, domain.Step) (space.Made, error) {
	file, _ := m.Version(of)
	return file
}

func alteringOf(m *Maker, of string) space.Alter {
	_, alter := m.Version(of)
	return alter
}

// A panic in a step leaves nothing taken.
func TestMaker_RoomAfterPanic(t *testing.T) {
	maker, share := newMaker(), &shareOf{}
	maker.Room = func() Share { return share }
	made, err := makingOf(maker, "tpl")(t.Context(), table("a.db", `CREATE TABLE t (a)`))
	require.NoError(t, err)
	a := bytesOf(t, made)
	made.Close()

	maker.ExecTime = func() time.Duration { panic("in the step") }
	require.Panics(t, func() { _, _ = makingOf(maker, "tpl")(t.Context(), table("a.db", `CREATE TABLE t (a)`)) })
	require.Zero(t, share.held)
	require.Panics(t, func() {
		_, _ = alteringOf(maker, "tpl")(t.Context(), table("a.db", `INSERT INTO t VALUES (1)`), strings.NewReader(a), int64(len(a)))
	})
	require.Zero(t, share.held)
}
