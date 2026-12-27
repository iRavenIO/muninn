package who

import (
	"context"
	"encoding/json"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/queue"
)

const (
	contentOpened = "odin.muninn.content.opened"
	timeForm      = "2006-01-02T15:04:05.000Z"
)

// RecordForm is the number of an access record's form (forms.txt).
const RecordForm = 1

// Record is one opening of a user's content by a member.
type Record struct {
	V      int     `json:"v"`
	Owner  string  `json:"owner"`
	Member string  `json:"member"`
	At     string  `json:"at"`
	Route  string  `json:"route"`
	File   *string `json:"file"`
	Query  *string `json:"query"`
	// Basis is why it was allowed: the value of muninn.members.access at the time.
	Basis string  `json:"basis"`
	Grant *string `json:"grant"`
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// record writes what a member opens. That the store does not take it means that there is no content.
func (g *Gate) record(ctx context.Context, d *decision, o Opening, file string, why basis) error {
	now := g.Clock.Now().UTC()
	b, err := json.Marshal(Record{V: RecordForm, Owner: d.owner, Member: d.member, At: now.Format(timeForm), Route: o.Route,
		File: optional(file), Query: optional(o.Query), Basis: why.name, Grant: optional(why.grant)})
	if err != nil {
		return err
	}
	if err := d.space.PutRecord(ctx, now, ids.New(domain.RecordPrefix), b); err != nil {
		if errs.Is(err, "key_service_unavailable") {
			return err
		}
		return errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	g.tell(ctx, contentOpened, queue.Actor{Kind: "user", ID: d.member}, d.owner,
		map[string]any{"space": d.owner, "member": d.member})
	return nil
}

// Records gives the user's own record, newest first, and the cursor of what follows.
func (g *Gate) Records(ctx context.Context, c credential.Caller, cursor string, limit int) ([]Record, string, error) {
	if !firstParty(c) {
		return nil, "", forbidden()
	}
	after := ""
	if cursor != "" {
		if err := httpx.DecodeCursor(cursor, &after); err != nil {
			return nil, "", err
		}
	}
	id, err := space.NewID(g.Tenant, c.User)
	if err != nil {
		return nil, "", forbidden()
	}
	h, err := space.ReadHeader(ctx, g.Spaces.Objects, id)
	if errs.Is(err, "not_found") {
		return []Record{}, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	raw, next, err := g.Spaces.Space(id, h).Records(ctx, after, min(max(limit, 1), 200))
	if err != nil {
		return nil, "", err
	}
	out := make([]Record, len(raw))
	for i, b := range raw {
		if err := json.Unmarshal(b, &out[i]); err != nil || out[i].V != 1 {
			return nil, "", errs.New("internal_error")
		}
	}
	if next != "" {
		next = httpx.EncodeCursor(next)
	}
	return out, next, nil
}
