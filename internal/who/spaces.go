package who

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// UserNumbers are the numbers of one user's space, as the cache has them. Files is nil where they are not known.
type UserNumbers struct {
	User      string     `json:"user"`
	Files     *int       `json:"files"`
	Bytes     int64      `json:"bytes"`
	ChangedAt *time.Time `json:"changed_at"`
}

// numbers reads an entry. The release before writes the bytes alone, as a number.
func numbers(user, entry string) (UserNumbers, bool) {
	if bytes, err := strconv.ParseInt(entry, 10, 64); err == nil {
		return UserNumbers{User: user, Bytes: bytes}, true
	}
	var n domain.Numbers
	if json.Unmarshal([]byte(entry), &n) != nil {
		return UserNumbers{}, false
	}
	return UserNumbers{User: user, Files: &n.Files, Bytes: n.Bytes, ChangedAt: n.ChangedAt}, true
}

// readTogether is how many entries are read at once: there is one for each user, and each is a call to the cache.
const readTogether = 100

// sizes reads the entries of the users, a group at a time.
func (g *Gate) sizes(ctx context.Context, users []string) ([]UserNumbers, error) {
	var all []UserNumbers
	for group := range slices.Chunk(users, readTogether) {
		got := make([]UserNumbers, len(group))
		errList := make([]error, len(group))
		var wg sync.WaitGroup
		for i, user := range group {
			wg.Go(func() {
				v, found, err := g.Spaces.Cache.Get(ctx, space.SizeKey(user))
				errList[i] = err
				if err == nil && found {
					got[i], _ = numbers(user, v)
				}
			})
		}
		wg.Wait()
		if err := errors.Join(errList...); err != nil {
			return nil, err
		}
		for _, n := range got {
			if n.User != "" {
				all = append(all, n)
			}
		}
	}
	return all, nil
}

// The orders of the list of spaces: by user, or the biggest or newest first.
const (
	ByUser    = "user"
	ByFiles   = "files"
	ByBytes   = "bytes"
	ByChanged = "changed_at"
)

func (a UserNumbers) before(b UserNumbers, sort string) int {
	var c int
	switch sort {
	case ByFiles:
		count := func(n *int) int {
			if n == nil {
				return -1
			}
			return *n
		}
		c = cmp.Compare(count(b.Files), count(a.Files))
	case ByBytes:
		c = cmp.Compare(b.Bytes, a.Bytes)
	case ByChanged:
		var x, y int64
		if a.ChangedAt != nil {
			x = a.ChangedAt.UnixMilli()
		}
		if b.ChangedAt != nil {
			y = b.ChangedAt.UnixMilli()
		}
		c = cmp.Compare(y, x)
	}
	return cmp.Or(c, cmp.Compare(a.User, b.User))
}

// UserSpaces gives a page of the spaces of users, numbers only, after the cursor of the page before. It reads the cache
// alone: a space that is not there yet comes with its next write, or with the daily work.
func (g *Gate) UserSpaces(ctx context.Context, sort, cursor string, limit int) ([]UserNumbers, string, error) {
	sort = cmp.Or(sort, ByUser)
	if !slices.Contains([]string{ByUser, ByFiles, ByBytes, ByChanged}, sort) {
		return nil, "", httpx.Invalid("sort")
	}
	var after *UserNumbers
	if cursor != "" {
		if err := httpx.DecodeCursor(cursor, &after); err != nil {
			return nil, "", err
		}
	}
	users, err := g.Spaces.Cache.SMembers(ctx, space.SizedKey)
	if err != nil {
		return nil, "", err
	}
	read, err := g.sizes(ctx, users)
	if err != nil {
		return nil, "", err
	}
	all := []UserNumbers{}
	for _, one := range read {
		if after == nil || one.before(*after, sort) > 0 {
			all = append(all, one)
		}
	}
	slices.SortFunc(all, func(a, b UserNumbers) int { return a.before(b, sort) })
	next := ""
	if len(all) > limit {
		all = all[:limit]
		next = httpx.EncodeCursor(all[limit-1])
	}
	return all, next, nil
}
