// Package search is the search index of a space: the pieces that a file is cut into, the
// table file of their words, and how two lists of hits become one. It opens no space.
package search

import (
	"strings"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/domain"
)

const (
	// MaxText is how much of a file is read.
	MaxText = 4 << 20
	// The characters of a piece, and of those how many a window of a text shares with the one before.
	pieceSize = 2000
	overlap   = 200
	// maxPieces is what one file has at most: a note of nothing but headings would have a million.
	maxPieces  = 5000
	maxHeading = 255 // characters
)

// Piece is a part of a file that is found as one.
type Piece struct {
	File    string
	Version int
	Seq     int
	Heading string // the last heading before it, empty for a text
	Text    string
	// Level says, in a list of hits, that the piece is exactly as good as the one before it.
	Level bool
}

// Indexed says whether the file is searched.
func Indexed(f *domain.File) bool {
	return f.DeletedAt == nil && (f.Kind == domain.KindNote || f.Kind == domain.KindText) &&
		!strings.HasPrefix(strings.ToLower(f.Path), domain.Reserved) && !domain.InCollection(f.Path)
}

// Cut gives the pieces of a file of the kind. body may be the start of it alone.
func Cut(kind string, body []byte) []Piece {
	text := strings.ReplaceAll(strings.ToValidUTF8(string(body), "\ufffd"), "\x00", "\ufffd")
	text = strings.TrimPrefix(text, "\ufeff")
	var out []Piece
	add := func(heading, text string) {
		if len(out) < maxPieces && (heading != "" || strings.TrimSpace(text) != "") {
			out = append(out, Piece{Seq: len(out), Heading: heading, Text: strings.TrimSpace(text)})
		}
	}
	if kind != domain.KindNote {
		for w := range windows(text) {
			add("", w)
		}
		return out
	}
	for heading, part := range sections(Body(text)) {
		n := 0
		for p := range paragraphs(part) {
			// A heading alone is found too, but once.
			if n == 0 || strings.TrimSpace(p) != "" {
				add(heading, p)
			}
			n++
		}
	}
	return out
}

// Body is a note without its front matter.
func Body(text string) string {
	first, rest, ok := strings.Cut(strings.TrimPrefix(text, "\ufeff"), "\n")
	if !ok || strings.TrimRight(first, " \t\r") != "---" {
		return text
	}
	for at := rest; at != ""; {
		var line string
		line, at, _ = strings.Cut(at, "\n")
		if strings.TrimRight(line, " \t\r") == "---" {
			return at
		}
	}
	return text
}

// ahead gives the place in s after n characters, or its end.
func ahead(s string, n int) int {
	at := 0
	for ; n > 0 && at < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[at:])
		at += size
	}
	return at
}

// windows cuts a text into pieces that overlap.
func windows(s string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for {
			end := ahead(s, pieceSize)
			if !yield(s[:end]) || end == len(s) {
				return
			}
			s = s[ahead(s, pieceSize-overlap):]
		}
	}
}

// sections cuts a note at its headings. A line in fenced code is none.
func sections(s string) func(func(heading, part string) bool) {
	return func(yield func(string, string) bool) {
		heading, start, fence := "", 0, ""
		for at := 0; at < len(s); {
			end := strings.IndexByte(s[at:], '\n') + at + 1
			if end == at {
				end = len(s)
			}
			line := strings.TrimSpace(s[at:end])
			switch {
			case fence != "":
				if strings.HasPrefix(line, fence) {
					fence = ""
				}
			case strings.HasPrefix(line, "```"), strings.HasPrefix(line, "~~~"):
				fence = line[:3]
			default:
				text := strings.TrimLeft(line, "#")
				if n := len(line) - len(text); n >= 1 && n <= 6 && (text == "" || text[0] == ' ' || text[0] == '\t') {
					// What stands before the first heading is a part only when there is something.
					if (at > start || heading != "") && !yield(heading, s[start:at]) {
						return
					}
					heading, start = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(text), "#")), end
					heading = heading[:ahead(heading, maxHeading)]
				}
			}
			at = end
		}
		yield(heading, s[start:])
	}
}

// paragraphs gives a part as it is, or cut at the ends of paragraphs when it is longer than a piece. A paragraph that is
// longer itself is cut as a text.
func paragraphs(s string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for {
			most := ahead(s, pieceSize)
			if most == len(s) {
				yield(s)
				return
			}
			end := strings.LastIndex(s[:most], "\n\n")
			if end > 0 && strings.TrimSpace(s[:end]) != "" {
				if !yield(s[:end]) {
					return
				}
				s = s[end+2:]
				continue
			}
			// The first paragraph is too long.
			long, rest, more := strings.Cut(strings.TrimLeft(s, "\n"), "\n\n")
			for w := range windows(long) {
				if !yield(w) {
					return
				}
			}
			if !more {
				return
			}
			s = rest
		}
	}
}
