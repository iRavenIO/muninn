package who

import (
	"context"
	"crypto/rand"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
)

// keptFor is how long a row that was read serves while the table does not answer.
const keptFor = time.Hour

// Kept reads shared spaces from the table at each decision. Only when the table does not answer it gives a row
// that it read before, and then only if the row was read less than keptFor ago and the cache still has the word
// that it had before the row was read: any change since, by any copy, takes the word away. So a narrower list and
// a removal are never passed over; what cannot be vouched for is refused.
type Kept struct {
	From  SharedSpaces
	Cache cache.Client
	Clock clock.Clock

	mu   sync.Mutex
	rows map[string]keptRow
}

type keptRow struct {
	space domain.SharedSpace
	word  string
	at    time.Time
}

// word gives the cache's word for a space, and makes one if there is none. It is empty while the space changes and
// when the cache does not answer.
func (k *Kept) word(ctx context.Context, id string) string {
	v, found, err := k.Cache.Get(ctx, markKey(id))
	if err == nil && !found {
		if _, err = k.Cache.SetNX(ctx, markKey(id), rand.Text(), markLife); err == nil {
			v, found, err = k.Cache.Get(ctx, markKey(id))
		}
	}
	if err != nil || !found || strings.HasPrefix(v, "!") {
		return ""
	}
	return v
}

func (k *Kept) keep(s domain.SharedSpace, word string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.rows == nil {
		k.rows = map[string]keptRow{}
	}
	if word == "" {
		delete(k.rows, s.ID)
		return
	}
	k.rows[s.ID] = keptRow{s, word, k.Clock.Now()}
}

func (k *Kept) held(id string) (keptRow, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	row, ok := k.rows[id]
	return row, ok && k.Clock.Now().Sub(row.at) < keptFor
}

func (k *Kept) ids() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []string
	for id := range k.rows {
		out = append(out, id)
	}
	return out
}

// Get implements SharedSpaces.
func (k *Kept) Get(ctx context.Context, id string) (domain.SharedSpace, bool, error) {
	word := k.word(ctx, id) // before the row: a change in between shows
	s, found, err := k.From.Get(ctx, id)
	switch {
	case err == nil && found:
		k.keep(s, word)
	case err == nil:
		k.keep(domain.SharedSpace{ID: id}, "")
	case errs.Is(err, "store_unavailable"):
		if row, ok := k.held(id); ok && row.word == k.word(ctx, id) {
			return row.space, true, nil
		}
	}
	return s, found, err
}

// List implements SharedSpaces. Without the table it gives those that it can vouch for.
func (k *Kept) List(ctx context.Context) ([]domain.SharedSpace, error) {
	before := map[string]string{}
	for _, id := range k.ids() {
		before[id] = k.word(ctx, id)
	}
	all, err := k.From.List(ctx)
	if err == nil {
		for _, s := range all {
			if word, ok := before[s.ID]; ok {
				k.keep(s, word)
				delete(before, s.ID)
			} else if _, _, err := k.Get(ctx, s.ID); err != nil {
				break // it is kept at another time
			}
		}
		for id := range before {
			k.keep(domain.SharedSpace{ID: id}, "")
		}
		return all, nil
	}
	if !errs.Is(err, "store_unavailable") {
		return nil, err
	}
	var out []domain.SharedSpace
	for id, word := range before {
		if row, ok := k.held(id); ok && word != "" && row.word == word {
			out = append(out, row.space)
		}
	}
	if len(out) == 0 {
		return nil, err
	}
	slices.SortFunc(out, func(a, b domain.SharedSpace) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
