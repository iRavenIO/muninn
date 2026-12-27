package domain

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/iRavenIO/odin/pkg/errs"
)

// Reserved begins the paths that only Muninn writes.
const Reserved = ".muninn/"

// Own says whether the file at p is Muninn's own. No caller is shown it, or opens it as a file.
func Own(p string) bool { return strings.HasPrefix(strings.ToLower(p), Reserved) }

// The search index of a space: the table file of its words, and the collection of the vectors of its pieces.
const (
	SearchFile       = Reserved + "search.db"
	SearchCollection = Reserved + "search"
)

// PathError is 400 path_invalid with the reason.
func PathError(reason string) error {
	return errs.New("path_invalid", map[string]any{"reason": reason})
}

// CheckPath holds a path to the rules of paths. muninn says that the author is Muninn itself.
func CheckPath(p string, muninn bool) error {
	switch {
	case p == "":
		return PathError("empty")
	case !utf8.ValidString(p):
		return PathError("not_utf8")
	case len(p) > 1024:
		return PathError("too_long")
	case strings.ContainsFunc(p, unicode.IsControl):
		return PathError("control_character")
	case !muninn && strings.HasPrefix(strings.ToLower(p), Reserved):
		return PathError("reserved")
	}
	for part := range strings.SplitSeq(p, "/") {
		switch {
		case part == "":
			return PathError("empty")
		case part == "." || part == "..":
			return PathError("dot_part")
		case len(part) > 255:
			return PathError("part_too_long")
		}
	}
	if !muninn && InCollection(p) {
		return PathError("inside_collection")
	}
	return nil
}
