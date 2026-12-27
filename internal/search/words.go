package search

import (
	"context"
	"strconv"
	"strings"
	"unicode"

	"github.com/iRavenIO/muninn/internal/sqlbox"
)

// Hits is how many each list has at most.
const Hits = 50

const (
	maxWords = 32
	maxWord  = 100 // characters
	// Form is the number of the index's form (forms.txt), which the index says of itself.
	Form = 1
)

// Schema makes the table file of the index.
func Schema() []sqlbox.Stmt {
	return []sqlbox.Stmt{
		{SQL: `CREATE VIRTUAL TABLE piece USING fts5 (text, heading, file UNINDEXED, version UNINDEXED, seq UNINDEXED, path UNINDEXED, kind UNINDEXED, tags UNINDEXED, front UNINDEXED, tokenize = 'unicode61 remove_diacritics 2')`},
		// The words of a deleted piece go at once, and not when FTS5 next brings its lists together.
		{SQL: `INSERT INTO piece (piece, rank) VALUES ('secure-delete', 1)`},
		{SQL: `CREATE TABLE done (file TEXT PRIMARY KEY, version INTEGER NOT NULL)`},
		{SQL: `CREATE TABLE pending_embed (file TEXT NOT NULL, version INTEGER NOT NULL, seq INTEGER NOT NULL, PRIMARY KEY (file, seq))`},
		{SQL: `CREATE TABLE meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`},
	}
}

// Meta is what the index says of itself.
type Meta struct {
	Commit    uint64 // the commit of the space that it reflects
	EmbedName string // what the vectors were made by, empty as long as there are none
	Dimension int
	Reindex   int64 // the newest order to build anew that was followed
}

// ReadMeta reads it.
func ReadMeta(ctx context.Context, d *sqlbox.DB) (m Meta, err error) {
	err = d.Each(ctx, sqlbox.Stmt{SQL: "SELECT k, v FROM meta"}, func(r sqlbox.Row) bool {
		switch v := string(r.Bytes(1)); string(r.Bytes(0)) {
		case "commit":
			m.Commit, _ = strconv.ParseUint(v, 10, 64)
		case "embed_name":
			m.EmbedName = v
		case "dimension":
			m.Dimension, _ = strconv.Atoi(v)
		case "reindex":
			m.Reindex, _ = strconv.ParseInt(v, 10, 64)
		}
		return true
	})
	return m, err
}

// Write gives the statements that store it.
func (m Meta) Write() []sqlbox.Stmt {
	var out []sqlbox.Stmt
	for _, kv := range [][2]string{{"form", strconv.Itoa(Form)}, {"commit", strconv.FormatUint(m.Commit, 10)}, {"embed_name", m.EmbedName},
		{"dimension", strconv.Itoa(m.Dimension)}, {"reindex", strconv.FormatInt(m.Reindex, 10)}} {
		out = append(out, sqlbox.Stmt{SQL: "INSERT OR REPLACE INTO meta (k, v) VALUES (?1, ?2)", Params: []any{kv[0], kv[1]}})
	}
	return out
}

// Expressions turns what a caller wrote into two searches that FTS5 reads as words and as nothing else: all of them,
// and any of them. There are none when it holds no word.
func Expressions(q string) []string {
	words := strings.FieldsFunc(q, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsNumber(c) && !unicode.IsMark(c) })
	var quoted []string
	for _, w := range words {
		if len(quoted) == maxWords {
			break
		}
		// A mark alone is no word.
		if strings.ContainsFunc(w, func(c rune) bool { return !unicode.IsMark(c) }) {
			quoted = append(quoted, `"`+w[:ahead(w, maxWord)]+`"`)
		}
	}
	switch len(quoted) {
	case 0:
		return nil
	case 1:
		return quoted
	}
	return []string{strings.Join(quoted, " AND "), strings.Join(quoted, " OR ")}
}

const columns = "file, version, seq, heading, text"

func piece(r sqlbox.Row) Piece {
	return Piece{File: string(r.Bytes(0)), Version: int(r.Int(1)), Seq: int(r.Int(2)), Heading: string(r.Bytes(3)), Text: string(r.Bytes(4))}
}

// Words finds the pieces that have the words of q, the best first, among those that keep takes.
func Words(ctx context.Context, d *sqlbox.DB, q string, keep func(file string, version int) bool) ([]Piece, error) {
	var out []Piece
	before := 0.0
	for _, x := range Expressions(q) {
		err := d.Each(ctx, sqlbox.Stmt{SQL: "SELECT " + columns + ", rank FROM piece WHERE piece MATCH ?1 ORDER BY rank", Params: []any{x}},
			func(r sqlbox.Row) bool {
				if keep(string(r.Bytes(0)), int(r.Int(1))) {
					p, now := piece(r), r.Float(5)
					p.Level = len(out) > 0 && now == before
					before = now
					out = append(out, p)
				}
				return len(out) < Hits
			})
		if err != nil || len(out) > 0 {
			return out, err
		}
	}
	return nil, nil
}

// At reads the piece in a row, if it is the one that is meant.
func At(ctx context.Context, d *sqlbox.DB, row int64, file string, seq int) (p Piece, found bool, err error) {
	err = d.Each(ctx, sqlbox.Stmt{SQL: "SELECT " + columns + " FROM piece WHERE rowid = ?1", Params: []any{row}}, func(r sqlbox.Row) bool {
		p = piece(r)
		found = p.File == file && p.Seq == seq
		return false
	})
	return p, found, err
}
