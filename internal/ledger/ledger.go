// Package ledger tells Vör, the ledger of the installation, of what Muninn did. It sends ids and numbers, and never a name that
// somebody wrote and never anything that a space holds.
package ledger

import (
	"context"
	"errors"

	"github.com/iRavenIO/aviary/go/record"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/vor/send"
	"github.com/iRavenIO/vor/tell"

	"github.com/iRavenIO/muninn/internal/domain"
)

// The acts that Muninn tells of.
const (
	LibraryShared = "library.shared"
	Erased        = "erased"
)

// mostGroups bounds a list in a record: a record that is too long could not be written, and the act would be refused for it.
const mostGroups = 64

// Teller is what the package needs of tell.Teller.
type Teller interface {
	Around(ctx context.Context, e send.Event, do func(end *send.Event) error) error
}

// Ledger builds the events. Without a Teller it tells nobody.
type Ledger struct {
	Teller Teller
	// Installation is the id of the tenant: it vouches for whoever an event names.
	Installation string
}

var errNothing = errors.New("ledger: the act changed nothing")

// around does an act between its two records. act says whether anything was done; if not, the record ends with an error. Only an
// error that refuses the act is its end: after another one, and after store_unavailable, nobody knows whether the store has written.
func (l Ledger) around(ctx context.Context, e send.Event, act func() (bool, error)) error {
	if l.Teller == nil {
		_, err := act()
		return err
	}
	err := l.Teller.Around(ctx, e, func(*send.Event) error {
		done, err := act()
		switch {
		case err == nil && !done:
			return errNothing
		case err == nil, errors.Is(err, domain.ErrNameTaken), errors.As(err, new(*errs.Error)) && !errs.Is(err, "store_unavailable"):
			return err
		}
		return tell.Unsure(err)
	})
	if errors.Is(err, errNothing) {
		return nil
	}
	return err
}

// by names who acts in this request. Work in the background acts as the system.
func (l Ledger) by(ctx context.Context) *record.Actor {
	a := &record.Actor{Kind: "system", VouchedBy: "odin", VoucherID: l.Installation}
	switch c := credential.From(ctx); {
	case c.Kind == credential.Key && c.Key != "":
		a.Kind, a.ID = "key", c.Key
	case c.User != "":
		a.Kind, a.ID = "person", c.User
	}
	return a
}

// Library is a shared space, and who reaches it.
type Library struct {
	ID          string
	Everyone    bool
	Read, Write []string // group ids
}

// Shared changes who reaches a shared space between two records. change is `made`, `changed` or `ended`, and the record says who
// reaches the space after it. act says whether it changed anything.
func (l Ledger) Shared(ctx context.Context, s Library, change string, act func() (bool, error)) error {
	return l.around(ctx, send.Event{Action: LibraryShared, Actor: l.by(ctx), Targets: []record.Target{{Type: "library", ID: s.ID}},
		Attrs: record.ObjectValue(text("change", change), record.Field("everyone", record.BoolValue(s.Everyone)),
			groups("read", s.Read), whole("read_count", len(s.Read)), groups("write", s.Write), whole("write_count", len(s.Write)))}, act)
}

// Erased erases a space between two records. owner is the id of a shared space, or the user whose own space it is, and objects how
// many objects it has.
func (l Ledger) Erased(ctx context.Context, owner string, objects int, erase func() error) error {
	kind := "own"
	if ids.Prefix(owner) == domain.SpacePrefix {
		kind = "shared"
	}
	return l.around(ctx, send.Event{Action: Erased, Actor: l.by(ctx), Targets: []record.Target{{Type: "library", ID: owner}},
		Attrs: record.ObjectValue(text("kind", kind), whole("objects", objects))}, func() (bool, error) { return true, erase() })
}

func groups(name string, list []string) record.Member {
	out := []record.Value{}
	for _, id := range list[:min(len(list), mostGroups)] {
		out = append(out, record.TextValue(id))
	}
	return record.Field(name, record.ArrayValue(out...))
}

func text(name, value string) record.Member { return record.Field(name, record.TextValue(value)) }

func whole(name string, n int) record.Member { return record.Field(name, record.WholeValue(int64(n))) }
