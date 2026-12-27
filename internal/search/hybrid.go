package search

import (
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/iRavenIO/muninn/internal/vec"
)

// Hit is a piece in an answer.
type Hit struct {
	Piece
	Score float64
}

// rankFrom is what is added to a rank, so that the first of a list does not outweigh the other list.
const rankFrom = 60

// Fuse makes one list of several, each with the best first: the score of a piece is the sum of 1 / (60 + rank) over the
// lists that have it. Pieces that are equally good in a list have one rank there.
func Fuse(lists ...[]Piece) []Hit {
	type key struct {
		file string
		seq  int
	}
	at := map[key]int{}
	var out []Hit
	for _, l := range lists {
		rank := 0
		for i, p := range l {
			if !p.Level {
				rank = i + 1
			}
			k := key{p.File, p.Seq}
			n, ok := at[k]
			if !ok {
				n = len(out)
				at[k], out = n, append(out, Hit{Piece: p})
			}
			out[n].Score += 1 / float64(rankFrom+rank)
		}
	}
	slices.SortStableFunc(out, func(a, b Hit) int { return cmp.Compare(b.Score, a.Score) })
	return out
}

// ItemID names the vector of a piece.
func ItemID(file string, seq int) string { return file + ":" + strconv.Itoa(seq) }

// FileOf is the file of the piece that an item is the vector of.
func FileOf(item string) (file string, seq int) {
	file, n, _ := strings.Cut(item, ":")
	seq, err := strconv.Atoi(n)
	if err != nil {
		return "", 0
	}
	return file, seq
}

// said is what the tags of an item say. Row is where the piece lies in the table file: its text is not kept twice.
type said struct {
	File string `json:"file"`
	Path string `json:"path"`
	Kind string `json:"kind"`
	Row  int64  `json:"row"`
}

// Item is the vector of a piece as the collection of the index has it.
func Item(file, path, kind string, seq int, row int64, vector []byte) (vec.Item, error) {
	if len(path) > 512 {
		path = "" // it is there for who looks at the file by hand; an answer takes the path from the space
	}
	b, err := json.Marshal(said{file, path, kind, row})
	return vec.Item{ID: ItemID(file, seq), Vector: vector, Tags: string(b)}, err
}

// RowOf is where the piece of a hit lies.
func RowOf(h *vec.Hit) int64 {
	var s said
	if json.Unmarshal(h.Tags, &s) != nil {
		return 0
	}
	return s.Row
}
