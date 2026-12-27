package search

import (
	"strconv"
	"strings"

	"github.com/iRavenIO/odin/pkg/cache"
)

// SeenKey names the entry of the newest commit of a space that its index has seen: when a commit changes no note and no
// text, the index is not written again.
func SeenKey(owner string) string { return cache.Key("muninn", "index", "seen", owner) }

// Seen is that entry: the commit, the newest order to build anew, and the embedding name.
func Seen(head uint64, order int64, name string) string {
	return strconv.FormatUint(head, 10) + " " + strconv.FormatInt(order, 10) + " " + name
}

// SeenHead reads the commit out of it; 0 for none.
func SeenHead(v string) uint64 {
	n, _, _ := strings.Cut(v, " ")
	head, _ := strconv.ParseUint(n, 10, 64)
	return head
}

// What an administrator can have built anew: the vectors, or all of the index.
const (
	ReindexMeaning = "meaning"
	ReindexAll     = "all"
)

// FullKey marks a space whose index has stopped at its largest size: what was written since is not found.
func FullKey(owner string) string { return cache.Key("muninn", "index", "full", owner) }
