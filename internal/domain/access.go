package domain

import (
	"math"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
)

// The values of the setting muninn.members.access.
const (
	AccessLogged  = "logged"
	AccessConsent = "consent"
	AccessNever   = "never"
)

// The states of a member's request.
const (
	Asked   = "asked"
	Granted = "granted"
	Refused = "refused"
	Ended   = "ended"
)

// AccessRequest is what a member asked of a user; granted, it is the consent of the one for the other until Until.
type AccessRequest struct {
	ID, User, Member, Reason, State string
	AskedAt                         time.Time
	Until                           time.Time // zero until it is granted
}

// SharedSpace is what of a shared space decides who may use it.
type SharedSpace struct {
	ID       string
	Name     string
	Version  int64    // of its row
	Everyone bool     // every user reads
	Read     []string // group ids
	Write    []string // group ids
}

// AskAgainAfter is how long after a no the same member waits before the same user is asked again.
const AskAgainAfter = 24 * time.Hour

// Gone says that commits a reader of the change feed asks for are not there any more, or never were: it begins again
// from the listing. head is where the space is.
func Gone(head uint64) error { return errs.New("changes_gone", map[string]any{"head": head}) }

// TooSoon says that a member asks again too soon after a no.
func TooSoon(left time.Duration) error {
	return errs.New("rate_limited", map[string]any{"retry_after": int(math.Ceil(left.Seconds()))})
}
