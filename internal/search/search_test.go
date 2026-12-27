package search

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/stretchr/testify/require"
)

func TestPieces_NoteByHeadings(t *testing.T) {
	note := "---\nsubject: hidden\n---\nbefore\n\n# One\nfirst\n\n```\n# no heading\n```\n## Two ##\n#tag is text\n# Alone\n"
	got := Cut(domain.KindNote, []byte(note))
	var said []string
	for i, p := range got {
		require.Equal(t, i, p.Seq)
		require.NotContains(t, p.Text, "hidden")
		said = append(said, p.Heading+"|"+p.Text)
	}
	require.Equal(t, []string{"|before", "One|first\n\n```\n# no heading\n```", "Two|#tag is text", "Alone|"}, said)

	// A long part is cut at its paragraphs, and nothing of it is lost.
	var long strings.Builder
	long.WriteString("# Long\n")
	for i := range 100 {
		fmt.Fprintf(&long, "paragraph %d %s\n\n", i, strings.Repeat("word ", 20))
	}
	got = Cut(domain.KindNote, []byte(long.String()))
	require.Greater(t, len(got), 4)
	all := ""
	for _, p := range got {
		require.Equal(t, "Long", p.Heading)
		require.LessOrEqual(t, utf8.RuneCountInString(p.Text), pieceSize)
		all += p.Text + "\n"
	}
	for i := range 100 {
		require.Contains(t, all, fmt.Sprintf("paragraph %d ", i))
	}
	require.LessOrEqual(t, len(Cut(domain.KindNote, []byte(strings.Repeat("# a\n", 100_000)))), maxPieces)
}

func TestPieces_TextWindows(t *testing.T) {
	var text strings.Builder
	for i := range 1500 {
		fmt.Fprintf(&text, "é%04d", i) // 5 characters
	}
	got := Cut(domain.KindText, []byte(text.String()))
	require.Len(t, got, 5) // 7,500 characters: each window begins 1,800 after the one before
	for i, p := range got[:4] {
		require.Equal(t, pieceSize, utf8.RuneCountInString(p.Text))
		require.True(t, strings.HasPrefix(got[i+1].Text, p.Text[ahead(p.Text, pieceSize-overlap):]), "no overlap after %d", i)
	}
	require.Empty(t, Cut(domain.KindText, []byte(" \n\t")))
	require.True(t, utf8.ValidString(Cut(domain.KindText, []byte("a\xff\x00b"))[0].Text))
}

func table(t *testing.T, texts ...string) *sqlbox.DB {
	t.Helper()
	f := sqlbox.New()
	t.Cleanup(f.Close)
	w, err := sqlbox.OpenWrite(context.Background(), f, 8<<20)
	require.NoError(t, err)
	list := Schema()
	for i, s := range texts {
		list = append(list, sqlbox.Stmt{SQL: "INSERT INTO piece (text, heading, file, version, seq) VALUES (?1, '', ?2, 1, 0)",
			Params: []any{s, fmt.Sprintf("f%d", i)}})
	}
	_, err = w.Exec(context.Background(), list)
	require.NoError(t, err)
	w.Close()
	d, err := sqlbox.OpenRead(context.Background(), f)
	require.NoError(t, err)
	t.Cleanup(d.Close)
	return d
}

func words(t *testing.T, d *sqlbox.DB, q string) []string {
	t.Helper()
	got, err := Words(context.Background(), d, q, func(string, int) bool { return true })
	require.NoError(t, err, "%q", q)
	out := []string{}
	for _, p := range got {
		out = append(out, p.File)
	}
	return out
}

func TestWords_Finds(t *testing.T) {
	d := table(t, "the cat sat on the mat", "a dog and a cat, a cat, a cat", "Über den Wolken", "nothing here")
	require.Equal(t, []string{"f1", "f0"}, words(t, d, "cat"), "the best first")
	require.Equal(t, []string{"f0"}, words(t, d, "cat mat"), "all words before any")
	require.Equal(t, []string{"f0"}, words(t, d, "mat unicorn"), "any word when not all are there")
	require.Equal(t, []string{"f2"}, words(t, d, "uber"))
	require.Empty(t, words(t, d, "unicorn"))
	got, err := Words(t.Context(), d, "cat", func(file string, _ int) bool { return file != "f1" })
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "f0", got[0].File)
}

func TestQueryText_CannotBreakMatchSyntax(t *testing.T) {
	d := table(t, "alpha beta", "gamma")
	for _, q := range []string{`"`, `alpha"`, `"alpha" OR "gamma`, `alpha NOT beta`, `file:f0 alpha`, `alpha*`, `^alpha`, `NEAR(alpha beta, 1)`,
		`{text}: alpha`, `alpha' ; DROP TABLE piece; --`, "alpha\x00beta", `(((`, `-`, "\u0301", `piece MATCH alpha`, `AND OR NOT`, strings.Repeat("alpha ", 5000)} {
		for _, f := range words(t, d, q) {
			require.Contains(t, []string{"f0", "f1"}, f)
		}
	}
	require.Equal(t, []string{"f0"}, words(t, d, `alpha NOT beta`), "NOT is a word, not an operator")
	require.Equal(t, []string{"f0"}, words(t, d, `alpha" beta`))
	require.Empty(t, words(t, d, `f0`), "the id of a file is no word of it")
}

func TestHybrid_ReciprocalRank(t *testing.T) {
	p := func(f string) Piece { return Piece{File: f} }
	got := Fuse([]Piece{p("a"), p("b"), p("c")}, []Piece{p("b"), p("d")})
	var names []string
	for _, h := range got {
		names = append(names, h.File)
	}
	require.Equal(t, []string{"b", "a", "d", "c"}, names)
	require.InDelta(t, 1.0/62+1.0/61, got[0].Score, 1e-12)
	require.InDelta(t, 1.0/61, got[1].Score, 1e-12)

	level := p("b")
	level.Level = true
	got = Fuse([]Piece{p("a"), level, p("c")})
	require.InDelta(t, got[0].Score, got[1].Score, 1e-12)
	require.InDelta(t, 1.0/63, got[2].Score, 1e-12)
}
