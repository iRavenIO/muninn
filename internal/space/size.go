package space

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/cache"
)

// SizedKey is the set of the users whose numbers the cache holds, for the list that an admin is shown.
const SizedKey = "muninn:sized"

// SizeKey is where the numbers of one space are.
func SizeKey(owner string) string { return cache.Key("muninn", "size", owner) }

// tellSize writes the numbers of the space. An emptied cache gets them again from the next write, or the daily work.
func (sp *Space) tellSize(ctx context.Context, st *domain.State) error {
	b, err := json.Marshal(st.Numbers())
	if err != nil {
		return err
	}
	err = sp.s.Cache.Set(ctx, SizeKey(sp.id.owner), string(b), 0)
	if strings.HasPrefix(sp.id.owner, domain.UserPrefix) {
		err = errors.Join(err, sp.s.Cache.SAdd(ctx, SizedKey, sp.id.owner))
	}
	return err
}
