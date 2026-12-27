package space

import (
	"context"
	"time"
)

const (
	// orphanAge is how old an object that no version names has to be before it is removed.
	orphanAge = time.Hour
	// commitWithin is the longest a writer takes from the start of its first upload to the start of its last try to
	// write the commit. After it the writer gives up. It is half of orphanAge: the rest is for the last request and
	// for clocks that do not agree.
	commitWithin = orphanAge / 2
)

// RemoveOrphans removes the objects under v/ that are older than an hour and that the state does not need, and says
// how many. It removes nothing when the state cannot be built.
func (sp *Space) RemoveOrphans(ctx context.Context) (int, error) {
	return sp.removeOrphans(ctx, sp.s.Clock.Now())
}

func (sp *Space) removeOrphans(ctx context.Context, now time.Time) (int, error) {
	// The objects are listed first and the state is read after: what was committed in between is in the state.
	prefix := sp.id.Key("v/")
	var old []string
	for after := ""; ; {
		page, err := sp.s.Objects.List(ctx, prefix, after)
		if err != nil {
			return 0, err
		}
		for _, o := range page {
			after = o.Key
			if now.Sub(o.Modified) > orphanAge {
				old = append(old, o.Key)
			}
		}
		if len(page) < listPage {
			break
		}
	}
	if len(old) == 0 {
		return 0, nil
	}
	key, err := sp.key(ctx)
	if err != nil {
		return 0, err
	}
	defer clear(key)
	st, err := sp.load(ctx, key)
	if err != nil {
		return 0, err
	}
	named := map[string]bool{}
	for name := range st.Objects() {
		named[sp.id.Key(name)] = true
	}
	removed := 0
	for _, k := range old {
		if named[k] {
			continue
		}
		// Proof: the state, read after the listing, does not name the object, and it is older than any write takes.
		if err := sp.s.Objects.Delete(ctx, k); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}
