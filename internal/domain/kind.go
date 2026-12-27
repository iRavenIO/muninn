package domain

import (
	"bytes"
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

// The kinds of a file.
const (
	KindNote    = "note"
	KindTable   = "table"
	KindVectors = "vectors"
	KindText    = "text"
	KindBlob    = "blob"
)

// KindHead is how much of a file's start says what it is.
const KindHead = 8 << 10

// Kinds are every kind.
func Kinds() []string { return []string{KindNote, KindTable, KindVectors, KindText, KindBlob} }

var textEndings = []string{".txt", ".json", ".csv", ".yaml", ".yml", ".toml", ".xml", ".html", ".css", ".js", ".ts",
	".py", ".go", ".rs", ".java", ".sh", ".sql", ".log"}

// A collection of vectors is the folder <path>.vec; the file CollectionFile in it says what it is.
const (
	CollectionEnding = ".vec"
	CollectionFile   = "collection.json"
	// LongestSegment is as long as the name of any other file in it can ever be (vec.SegmentPath).
	LongestSegment = "seg-999999999999-999999999-999999999.db"
)

// CheckCollection holds the path of a new collection to the rules of paths: its own, and that of every file which will
// lie in its folder. The folder of a collection is not the place of another one.
func CheckCollection(p string) error {
	if err := CheckPath(p, false); err != nil {
		return err
	}
	if InCollection(p + "/") {
		return PathError("inside_collection")
	}
	return CheckPath(p+CollectionEnding+"/"+LongestSegment, true)
}

// CollectionOf is the path of the collection that the file at p lies in, without its ending, or "" when it lies in
// none. Muninn writes these folders itself, so the ending is in small letters and nothing lies deeper.
func CollectionOf(p string) string {
	folder, ok := strings.CutSuffix(path.Dir(p), CollectionEnding)
	if !ok {
		return ""
	}
	return folder
}

// InCollection says whether the path is under a folder whose name ends .vec.
func InCollection(p string) bool {
	parts := strings.Split(strings.ToLower(p), "/")
	return slices.ContainsFunc(parts[:len(parts)-1], func(s string) bool { return strings.HasSuffix(s, ".vec") })
}

// KindOf is the kind of a file from its path and first bytes, or the one the caller gave.
func KindOf(p string, first []byte, given string) string {
	if slices.Contains(Kinds(), given) {
		return given
	}
	if InCollection(p) {
		return KindVectors
	}
	switch ending := strings.ToLower(path.Ext(p)); {
	case ending == ".md":
		return KindNote
	case ending == ".db" || ending == ".sqlite":
		if bytes.HasPrefix(first, []byte("SQLite format 3\x00")) {
			return KindTable
		}
	case slices.Contains(textEndings, ending):
		if isText(first) {
			return KindText
		}
	}
	return KindBlob
}

// isText says whether the start of a file is UTF-8 without a zero byte. The start may end inside a letter.
func isText(first []byte) bool {
	if len(first) >= KindHead {
		first = first[:KindHead]
		for i := 1; i < utf8.UTFMax; i++ {
			if at := len(first) - i; utf8.RuneStart(first[at]) {
				if !utf8.FullRune(first[at:]) {
					first = first[:at]
				}
				break
			}
		}
	}
	return utf8.Valid(first) && bytes.IndexByte(first, 0) < 0
}
