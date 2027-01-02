package space

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

// ErrSpaceThere is a space that was to be removed and still has its header: it was not deleted, and nothing of it goes.
var ErrSpaceThere = errors.New("space: it has a header, so it was not deleted")

// Headed says whether the space has its header. The store is asked in two ways, and only two times no is a no.
func (s *Spaces) Headed(ctx context.Context, id ID) (bool, error) {
	name := id.Key(HeaderName)
	o, err := s.Objects.Get(ctx, name)
	if err == nil {
		_ = o.Close()
		return true, nil
	}
	if !errs.Is(err, "not_found") {
		return false, err
	}
	page, err := s.Objects.List(ctx, name, "")
	return slices.ContainsFunc(page, func(o blob.Object) bool { return o.Key == name }), err
}

// lookAgain is how many objects of a deleted space are removed between two looks for its header.
const lookAgain = 100

// Remains counts what is left of a space whose header is gone. It goes through the whole listing: a header that is
// found anywhere in it, or before or after it, is ErrSpaceThere.
func (s *Spaces) Remains(ctx context.Context, id ID) (int, error) {
	there, err := s.Headed(ctx, id)
	if err != nil {
		return 0, err
	}
	if there {
		return 0, ErrSpaceThere
	}
	n := 0
	for after := ""; ; {
		page, err := s.Objects.List(ctx, id.Key(""), after)
		if err != nil {
			return 0, err
		}
		if len(page) == 0 {
			return n, nil
		}
		for _, o := range page {
			if o.Key == id.Key(HeaderName) || !strings.HasPrefix(o.Key, id.Key("")) {
				return 0, ErrSpaceThere
			}
			after = o.Key
		}
		n += len(page)
	}
}

// Count is how many objects a space has beside its header.
func (s *Spaces) Count(ctx context.Context, id ID) (int, error) {
	n := 0
	for after := ""; ; {
		page, err := s.Objects.List(ctx, id.Key(""), after)
		if err != nil || len(page) == 0 {
			return n, err
		}
		for _, o := range page {
			if o.Key != id.Key(HeaderName) {
				n++
			}
		}
		after = page[len(page)-1].Key
	}
}

// RemoveSpace removes at most most objects of a space whose header is gone, and says whether that was all.
//
// A header may come back meanwhile. So nothing goes before the whole listing was without one, and it is looked for
// again before each lookAgain objects. The object store has no removal with a condition that every store knows, so this
// is as near as it gets. What names other things goes after them: first the files, then the snapshots, and the commits
// last and from the first on. A space that came back in the middle then says that something is missing. It never opens
// as an older one, or as an empty one whose numbers are given out again.
//
// The prefix ends with a slash: no other space begins with it.
func (s *Spaces) RemoveSpace(ctx context.Context, id ID, most int) (removed int, done bool, err error) {
	if n, err := s.Remains(ctx, id); err != nil {
		return 0, false, err
	} else if n == 0 {
		return 0, true, s.forgetTold(ctx, id.owner)
	}
	for _, dir := range []string{"v/", "access/", "snap/", "log/", ""} {
		for {
			page, err := s.Objects.List(ctx, id.Key(dir), "")
			if err != nil {
				return removed, false, err
			}
			if len(page) == 0 {
				break
			}
			for i, o := range page {
				if removed == most {
					return removed, false, nil
				}
				if i%lookAgain == 0 {
					if there, err := s.Headed(ctx, id); err != nil {
						return removed, false, err
					} else if there {
						return removed, false, ErrSpaceThere
					}
				}
				if o.Key == id.Key(HeaderName) || !strings.HasPrefix(o.Key, id.Key("")) {
					return removed, false, ErrSpaceThere
				}
				// Proof: the caller asked for the owner's row before (index.Worker.remove), and the header is gone.
				if err := s.Objects.Delete(ctx, o.Key); err != nil {
					return removed, false, err
				}
				removed++
			}
		}
	}
	return removed, true, s.forgetTold(ctx, id.owner)
}

// forgetTold removes what the cache says of a space.
func (s *Spaces) forgetTold(ctx context.Context, owner string) error {
	return errors.Join(s.Cache.Del(ctx, cache.Key("muninn", "head", owner)), s.Cache.Del(ctx, SizeKey(owner)), s.Cache.SRem(ctx, SizedKey, owner))
}

// Next gives the space after the one with this place in the bucket, and its own place; "" is the beginning. A space
// without a header is given too. It costs one request for a space.
func (s *Spaces) Next(ctx context.Context, tenant, after string) (id ID, place string, found bool, err error) {
	for _, dir := range []string{"s/", "u/"} {
		if after != "" && !strings.HasPrefix(after, dir) {
			if after > dir {
				continue // this folder is done
			}
			after = ""
		}
		for {
			page, err := s.Objects.List(ctx, dir, after)
			if err != nil {
				return ID{}, "", false, err
			}
			if len(page) == 0 {
				break
			}
			owner, _, inside := strings.Cut(strings.TrimPrefix(page[0].Key, dir), "/")
			if !inside {
				after = page[0].Key
				continue
			}
			// "0" is the byte after "/": the listing goes on behind everything of this one.
			after = dir + owner + "0"
			if id, err := NewID(tenant, owner); err == nil && id.dir == dir {
				return id, after, true, nil
			}
		}
		after = ""
	}
	return ID{}, "", false, nil
}

// Tell writes the number of the newest commit and the size of the space into the cache, where a write that could not
// tell them left old ones, or none.
func (sp *Space) Tell(ctx context.Context) error {
	st, err := sp.State(ctx)
	if err != nil {
		return err
	}
	return sp.tell(ctx, st)
}

func (sp *Space) tell(ctx context.Context, st *domain.State) error {
	return errors.Join(
		sp.s.Cache.Set(ctx, cache.Key("muninn", "head", sp.id.owner), strconv.FormatUint(st.Head, 10), domain.IdemLife),
		sp.tellSize(ctx, st))
}

// Lease is the right of one copy to work on a space. It keeps two copies from doing the same work twice; it is not what
// keeps the space whole. That is the number of the commit, which only one can write.
type Lease struct {
	s                 *Spaces
	key, value, owner string
}

// Lease takes the lock muninn:<work>:<owner>, or says that another has it.
func (s *Spaces) Lease(ctx context.Context, work, owner string, life time.Duration) (*Lease, bool, error) {
	l := &Lease{s, cache.Key("muninn", work, owner), rand.Text(), owner}
	ok, err := s.Cache.SetNX(ctx, l.key, l.value, life)
	if err != nil || !ok {
		return nil, false, err
	}
	return l, true, nil
}

// Still says that this copy still has the lease. What cannot be known is a no.
func (l *Lease) Still(ctx context.Context) bool {
	v, ok, err := l.s.Cache.Get(ctx, l.key)
	return err == nil && ok && v == l.value
}

// Release gives it back, also when the work was stopped.
func (l *Lease) Release(ctx context.Context) {
	end, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if _, err := l.s.Cache.Run(end, unlock, []string{l.key}, l.value); err != nil {
		logx.Event(end, "muninn.lease_left", logx.ID(l.owner), logx.ErrorKind("cache"))
	}
}
