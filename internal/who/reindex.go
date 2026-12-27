package who

import (
	"context"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
)

// Orders is where the orders to build anew are kept.
type Orders interface {
	// Start writes the order, unless one of its kind is running: then it gives that one and false.
	Start(ctx context.Context, o domain.Order) (domain.Order, bool, error)
	// Orders gives the newest order of each kind.
	Orders(ctx context.Context) ([]domain.Order, error)
	// Failed gives the spaces and collections that an order could not build.
	Failed(ctx context.Context, kind string, number int64) ([]domain.Rebuilt, error)
}

// OrderState is how one order goes or ended. It holds ids, names of settings, codes and numbers.
type OrderState struct {
	What      string `json:"what"`
	Name      string `json:"name"`
	Dimension int    `json:"dimension"`
	State     string `json:"state"`
	OrderedBy string `json:"ordered_by"`
	OrderedAt string `json:"ordered_at"`
	// Waiting says why a running order does not go on just now.
	Waiting        string `json:"waiting,omitempty"`
	Counted        bool   `json:"counted"`
	Items          int64  `json:"items"`
	Characters     int64  `json:"characters"`
	SpacesFollowed int    `json:"spaces_followed"`
	SpacesFailed   int    `json:"spaces_failed"`
	// Failed names at most 100 of the spaces and collections that could not be built, each with a code.
	Failed []Failure `json:"failed"`
}

// Failure is one space, or one collection of it, that could not be built.
type Failure struct {
	Space      string `json:"space"`
	Collection string `json:"collection,omitempty"`
	// Item is one item that has no vector, by the first 16 characters of the SHA-256 of its id.
	Item   string `json:"item,omitempty"`
	Reason string `json:"reason"`
	// MissingBytes is how much room a full space lacks.
	MissingBytes int64 `json:"missing_bytes,omitempty"`
}

// Reindexing gives the newest order of each kind.
func (g *Gate) Reindexing(ctx context.Context) ([]OrderState, error) {
	away := errs.New("store_unavailable", map[string]any{"store": "rqlite"})
	all, err := g.Orders.Orders(ctx)
	if err != nil {
		return nil, away
	}
	out := []OrderState{}
	for _, o := range all {
		s := OrderState{What: o.Kind, Name: o.Name, Dimension: o.Dimension, State: "running", OrderedBy: o.By,
			OrderedAt: o.At.Format(domain.TimeForm), Waiting: o.Held, Counted: o.Counted, Items: o.Items, Characters: o.Characters,
			SpacesFollowed: o.Followed, SpacesFailed: o.FailedSpaces, Failed: []Failure{}}
		if o.Done {
			s.State = "done"
		}
		failed, err := g.Orders.Failed(ctx, o.Kind, o.Number)
		if err != nil {
			return nil, away
		}
		for _, f := range failed {
			s.Failed = append(s.Failed, Failure{Space: f.Owner, Collection: f.File, Item: f.Item, Reason: f.Reason, MissingBytes: f.Missing})
		}
		out = append(out, s)
	}
	return out, nil
}

func init() {
	errs.Register("already_running", 409, "This is already being done.")
}

// Reindex orders that the search index of every space is built anew, or its vectors alone. name is the embedding name
// of now. Nothing of a space is opened here: the service `index` follows, space by space.
func (g *Gate) Reindex(ctx context.Context, c credential.Caller, what, name string) error {
	if what != search.ReindexMeaning && what != search.ReindexAll {
		return invalid("what", "meaning_or_all")
	}
	// A copy of the release before knows nothing of the order, and would read a collection in the middle of its switch.
	if g.WriteOld != nil && g.WriteOld(ctx) {
		return errs.New("upgrade_running")
	}
	now := g.Clock.Now()
	actor := actorOf(c)
	was, started, err := g.Orders.Start(ctx, domain.Order{Kind: what, Name: name, By: actor.Kind + ":" + actor.ID, Number: now.UnixMilli(), At: now.UTC()})
	if err != nil {
		return errs.New("store_unavailable", map[string]any{"store": "rqlite"})
	}
	if !started {
		return errs.New("already_running", map[string]any{"what": was.Kind, "state": "running", "name": was.Name,
			"ordered_by": was.By, "ordered_at": was.At.Format(domain.TimeForm), "spaces_followed": was.Followed})
	}
	g.audit(ctx, actor, "index", what)
	return nil
}
