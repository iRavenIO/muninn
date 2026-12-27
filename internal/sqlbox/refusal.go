package sqlbox

import (
	"context"
	"errors"
	"slices"
	"strings"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"

	_ "github.com/iRavenIO/muninn/internal/domain" // makes the codes known
)

// Why a statement is refused: details.reason of sql_refused. No error of this package holds a word of a statement, a
// name or a value, nor what SQLite said, which quotes them.
const (
	TriggerDeletes = "trigger_deletes" // a trigger of the file would delete while only adding is allowed
	NotAllowed     = "not_allowed"     // outside the rules in the README of this package
	Several        = "several"         // more than one statement, or none
	Wrong          = "wrong"           // SQLite cannot run it: a misspelling, a table or column that is not there
	Params         = "params"          // not as many values as places for them, or a value of another kind
	Constraint     = "constraint"      // a rule of the table does not hold
	Columns        = "columns"         // more than 100 columns in the answer
	TooLong        = "too_long"        // a statement or a value is too long
	Stopped        = "stopped"         // it took too much memory, or SQLite failed at it
	Damaged        = "damaged"         // the file is not a whole SQLite file
)

func refused(reason string) error {
	return errs.New("sql_refused", map[string]any{"reason": reason})
}

// errTime is why the context of a statement ended when its time did.
var errTime = errors.New("sqlbox: the time is over")

// faulty is a fault of ours: a bound that SQLite did not take, a part of the binding that is not as it was. It is
// logged, and it is not told as a mistake of the caller.
type faulty struct{ kind logx.Word }

func (faulty) Error() string { return "sqlbox: SQLite could not be set up" }

// fault says that err, met while a connection is set up, is no answer to a statement. What the file or the memory is
// at fault for stays what it is.
func fault(err error) error {
	for _, code := range []sqlite3.ErrorCode{sqlite3.NOMEM, sqlite3.FULL, sqlite3.CORRUPT, sqlite3.NOTADB, sqlite3.INTERRUPT} {
		if errors.Is(err, code) {
			return err
		}
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, sqlite3.ERROR) {
		// To register the search SQLite reads the schema, and says this of one that it cannot read.
		return refused(Damaged)
	}
	return faulty{"setup"}
}

// told turns an error of SQLite into the one the caller gets.
func (d *DB) told(ctx context.Context, err error) error {
	var known *errs.Error
	var ours faulty
	var code sqlite3.ErrorCode
	switch {
	case err == nil:
		return nil
	case errors.As(err, &known):
		return err
	case ctx.Err() != nil:
		if errors.Is(context.Cause(ctx), errTime) {
			return errs.New("sql_timeout")
		}
		return ctx.Err()
	case errors.As(err, &ours):
		logx.Event(ctx, "muninn.sql.fault", logx.ErrorKind(ours.kind))
		return ours
	case !errors.As(err, &code):
		logx.Event(ctx, "muninn.sql.fault", logx.ErrorKind("unexpected"))
		return faulty{"unexpected"}
	case d.guard.deleting:
		return refused(TriggerDeletes)
	case d.guard.refused || errors.Is(err, sqlite3.AUTH) || errors.Is(err, sqlite3.READONLY):
		return refused(NotAllowed)
	case d.layer.table.full:
		return errs.New("file_too_large")
	case errors.Is(err, sqlite3.FULL), errors.Is(err, sqlite3.NOMEM):
		return refused(Stopped)
	case errors.Is(err, sqlite3.TOOBIG):
		return refused(TooLong)
	case errors.Is(err, sqlite3.CONSTRAINT):
		return refused(Constraint)
	case errors.Is(err, sqlite3.CORRUPT), errors.Is(err, sqlite3.NOTADB), errors.Is(err, sqlite3.IOERR),
		errors.Is(err, sqlite3.CANTOPEN):
		return refused(Damaged)
	case forbidden(err, d.guard.write):
		return refused(NotAllowed)
	}
	return refused(Wrong)
}

// away are functions that other programs give SQLite and this build has not, by their names or how they begin. SQLite
// then says that there is no such function, before it asks the authorizer. To the caller they are a no like the others.
var (
	away   = set("load_extension readfile writefile edit fts3_tokenizer base64 base85 unhex json_patch jsonb_patch")
	awayBy = []string{"sqlite_", "regexp", "decimal", "ieee754", "uuid"}
	// awayTables are the modules of that kind.
	awayTables = set("generate_series dbstat fts3 fts4 fts5vocab rtree rtree_i32 geopoly fts3tokenize bytecode tables_used fsdir zipfile")
	// ownWords is how SQLite begins its own no to what the list refuses: a name of its own, an index or a trigger on a
	// table of its own or one behind FTS5, and what is in the schema temp. It says that before it asks the authorizer.
	ownWords = []string{"object name reserved for internal use: ", "cannot create a temp index on non-temp table",
		"cannot create trigger on system table", "cannot create triggers on shadow tables", "no such index: temp.",
		"no such view: temp.", "no such trigger: temp.", "cannot vacuum", "unsafe use of "}
)

// forbidden says whether SQLite could not run a statement because of something that the authorizer
// refuses, and not because of a mistake. SQLite has one code for both, so what it says is looked at. write says that
// the statement was run as a change.
func forbidden(err error, write bool) bool {
	_, said, _ := strings.Cut(err.Error(), "SQL logic error: ")
	said = strings.ToLower(said)
	if name, is := strings.CutPrefix(said, "no such function: "); is {
		return noFunction(name)
	}
	if name, is := strings.CutPrefix(said, "wrong number of arguments to function "); is {
		return noFunction(strings.TrimSuffix(name, "()"))
	}
	if name, is := strings.CutPrefix(said, "no such table: "); is {
		name = strings.TrimPrefix(name, "main.") // so in a view
		pragma, is := strings.CutPrefix(name, "pragma_")
		return awayTables[name] || strings.HasPrefix(name, "sqlite_") || strings.HasPrefix(name, "temp.") || is && !pragmas[pragma]
	}
	if slices.ContainsFunc(ownWords, func(p string) bool { return strings.HasPrefix(said, p) }) {
		return true
	}
	if strings.HasPrefix(said, "trigger ") && strings.HasSuffix(said, " cannot reference objects in database temp") {
		return true
	}
	if !write && strings.HasPrefix(said, "no such trigger: ") {
		return true // a query may drop none, whichever are there
	}
	// Not where a caller's name ends in these words.
	return strings.HasPrefix(said, "table ") && !strings.Contains(said, " has no column named ") &&
		slices.ContainsFunc([]string{"dropped", "altered", "indexed", "modified"}, func(what string) bool {
			return strings.HasSuffix(said, " may not be "+what)
		})
}

func noFunction(name string) bool {
	return away[name] || slices.ContainsFunc(awayBy, func(p string) bool { return strings.HasPrefix(name, p) })
}
