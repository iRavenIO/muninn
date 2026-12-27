package who

import (
	"context"
	"time"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/queue"
)

const (
	accessRequested = "odin.muninn.access.requested"
	accessAnswered  = "odin.muninn.access.answered"

	mailSend   = "odin.cmd.mail.send"
	mailAsked  = "draupnir/access_request"
	mailLife   = time.Hour
	maxReason  = 500
	listedAsks = 100
)

// Consents keeps the requests of members. Every write is safe to send twice. Nothing of it is kept in a cache.
type Consents interface {
	// Ask keeps r unless the member already has a request open with the user, and gives the open one.
	Ask(ctx context.Context, r domain.AccessRequest) (domain.AccessRequest, error)
	Get(ctx context.Context, user, id string) (domain.AccessRequest, bool, error)
	List(ctx context.Context, user string, limit int) ([]domain.AccessRequest, error)
	// Answer sets the state of a request that is still asked.
	Answer(ctx context.Context, user, id, state string, at, until time.Time) error
	// End ends every consent the user gave the member.
	End(ctx context.Context, user, member string, at time.Time) error
	// Forget removes every request that was made to the user, and every one that the user made as a member.
	Forget(ctx context.Context, user string) error
	// Newest gives the last request of the member to the user, and when it was answered.
	Newest(ctx context.Context, user, member string) (r domain.AccessRequest, answered time.Time, found bool, err error)
	// Live gives the id of a consent that holds at now.
	Live(ctx context.Context, user, member string, now time.Time) (string, bool, error)
}

// Ask is a member's request to see a user's content.
func (g *Gate) Ask(ctx context.Context, c credential.Caller, user, reason string) (domain.AccessRequest, error) {
	var none domain.AccessRequest
	if !firstParty(c) || !authz.RoleHolds(c.Role, contentRead) {
		return none, forbidden()
	}
	switch g.MembersAccess() {
	case domain.AccessConsent:
	case domain.AccessLogged:
		// There is nothing to ask for.
		return none, errs.New("invalid_request")
	default:
		return none, errs.New("content_closed")
	}
	if !ids.Valid(user, domain.UserPrefix) {
		return none, notVisible()
	}
	if user == c.User {
		return none, httpx.Invalid("user")
	}
	if n := utf8.RuneCountInString(reason); n < 1 || n > maxReason || !utf8.ValidString(reason) {
		return none, httpx.Invalid("reason")
	}
	for _, id := range []string{c.User, user} {
		if err := g.notDeleted(ctx, id); err != nil {
			return none, err
		}
	}
	if _, err := g.published(ctx, user); err != nil {
		return none, err
	}
	now := g.Clock.Now().UTC()
	r := domain.AccessRequest{ID: ids.New(domain.GrantPrefix), User: user, Member: c.User, Reason: reason,
		State: domain.Asked, AskedAt: now.Truncate(time.Millisecond)}
	kept, err := g.Consents.Ask(ctx, r)
	if err != nil {
		return none, err
	}
	if kept.ID == r.ID {
		actor := queue.Actor{Kind: "user", ID: c.User}
		g.tell(ctx, accessRequested, actor, user, map[string]any{"space": user, "member": c.User})
		g.tell(ctx, mailSend, actor, user, map[string]any{"id": ids.New("mlr"), "template": mailAsked,
			"to": map[string]any{"user": user}, "data": map[string]any{"link": g.BaseURL + "/access"},
			"expires_at": now.Add(mailLife).Format(timeForm)})
	}
	return kept, nil
}

// Asked lists what members asked of the user, newest first.
func (g *Gate) Asked(ctx context.Context, c credential.Caller) ([]domain.AccessRequest, error) {
	if !firstParty(c) {
		return nil, forbidden()
	}
	return g.Consents.List(ctx, c.User, listedAsks)
}

// Mine gives the caller, a member who may ask, their own newest request to the user: nil when they made none, and the
// time that is left before they may ask again after a no.
func (g *Gate) Mine(ctx context.Context, c credential.Caller, user string) (*domain.AccessRequest, time.Duration, error) {
	if !firstParty(c) || !authz.RoleHolds(c.Role, contentRead) {
		return nil, 0, forbidden()
	}
	if !ids.Valid(user, domain.UserPrefix) {
		return nil, 0, notVisible()
	}
	r, answered, found, err := g.Consents.Newest(ctx, user, c.User)
	if err != nil || !found {
		return nil, 0, err
	}
	var left time.Duration
	if r.State == domain.Refused {
		left = max(answered.Add(domain.AskAgainAfter).Sub(g.Clock.Now()), 0)
	}
	return &r, left, nil
}

// own gives one request made to the caller, who is signed in themselves.
func (g *Gate) own(ctx context.Context, c credential.Caller, id string) (domain.AccessRequest, error) {
	if !firstParty(c) {
		return domain.AccessRequest{}, forbidden()
	}
	if err := g.notDeleted(ctx, c.User); err != nil {
		return domain.AccessRequest{}, err
	}
	r, found, err := g.Consents.Get(ctx, c.User, id)
	if err == nil && !found {
		err = errs.New("not_found")
	}
	return r, err
}

// The most that a consent holds, in hours: one week.
const maxHours = 168

// Hours is what a yes would hold for now: muninn.members.consent_hours, at least 1 and at most 168.
func (g *Gate) Hours() int64 { return min(max(g.ConsentHours(), 1), maxHours) }

// Answer is the user's yes or no. A yes names the hours the user was shown and holds for them from now; when
// the setting gives another number by then, nothing is agreed. A no ignores them.
func (g *Gate) Answer(ctx context.Context, c credential.Caller, id string, yes bool, hours int64) (domain.AccessRequest, error) {
	r, err := g.own(ctx, c, id)
	if err != nil {
		return r, err
	}
	want, until := domain.Refused, time.Time{}
	now := g.Clock.Now().UTC().Truncate(time.Millisecond)
	if yes {
		want = domain.Granted
	}
	if r.State == domain.Asked {
		// Only an open request is checked, so that a repeated yes stays no fault.
		if yes {
			if hours < 1 || hours > maxHours {
				return domain.AccessRequest{}, httpx.Invalid("hours")
			}
			if held := g.Hours(); hours != held {
				return domain.AccessRequest{}, errs.New("version_conflict", map[string]any{"hours": held})
			}
			until = now.Add(time.Duration(hours) * time.Hour)
		}
		if err := g.Consents.Answer(ctx, c.User, id, want, now, until); err != nil {
			return r, err
		}
		if r, err = g.own(ctx, c, id); err != nil {
			return r, err
		}
	}
	if r.State != want {
		return domain.AccessRequest{}, errs.New("version_conflict")
	}
	g.tell(ctx, accessAnswered, queue.Actor{Kind: "user", ID: c.User}, c.User,
		map[string]any{"space": c.User, "member": r.Member})
	return r, nil
}

// End is the user's ending of a consent: every one that the member of this request has for this space.
func (g *Gate) End(ctx context.Context, c credential.Caller, id string) error {
	r, err := g.own(ctx, c, id)
	if err != nil {
		return err
	}
	return g.Consents.End(ctx, c.User, r.Member, g.Clock.Now())
}
