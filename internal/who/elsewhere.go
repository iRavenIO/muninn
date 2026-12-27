package who

import (
	"context"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
)

// Elsewhere looks, for one caller and one request, at files of spaces other than the one of the request: what a
// reference goes to. Every look is a decision of the gate, and a member's is recorded like any opening.
type Elsewhere struct {
	g      *Gate
	c      credential.Caller
	route  string
	spaces map[string]Access
	states map[string]*domain.State // of spaces whose opening is not recorded
}

// Elsewhere gives the looker of a request; route is its pattern.
func (g *Gate) Elsewhere(c credential.Caller, route string) *Elsewhere {
	return &Elsewhere{g: g, c: c, route: route, spaces: map[string]Access{}, states: map[string]*domain.State{}}
}

// closed says that the caller may not see it, as against a fault.
func closed(err error) bool {
	for _, code := range []string{"space_not_found", "forbidden", "content_closed", "consent_needed"} {
		if errs.Is(err, code) {
			return true
		}
	}
	return false
}

// File gives a file of a space. hidden says that the caller may not read the space: it is decided before the file is
// looked for, so that nothing differs with whether the file is there. Without hidden, nil is a file that is not there,
// that is in the trash, or that does not have the version (0 is the newest). own says that it is Muninn's own file,
// which nobody is shown: it comes without the file too, and a route answers it like a name that does not exist.
func (e *Elsewhere) File(ctx context.Context, space, file string, version int) (f *domain.File, hidden, own bool, err error) {
	a, ok := e.spaces[space]
	if !ok {
		a, err = e.g.Resolve(ctx, e.c, space, true)
		if closed(err) {
			err = nil // the zero Access, which may not read
		}
		if err != nil {
			return nil, false, false, err
		}
		e.spaces[space] = a
	}
	if !a.CanRead() {
		return nil, true, false, nil
	}
	st := e.states[space]
	if st == nil {
		rd, err := a.Read(ctx, Opening{Route: e.route, File: file})
		if err == nil {
			st, err = rd.State(ctx)
		}
		if closed(err) {
			return nil, true, false, nil
		}
		if err != nil {
			return nil, false, false, err
		}
		if !a.Records() {
			e.states[space] = st
		}
	}
	f = st.Files[file]
	if f != nil && domain.Own(f.Path) {
		return nil, false, true, nil
	}
	if f == nil || f.DeletedAt != nil || version != 0 && !f.Has(version) {
		return nil, false, false, nil
	}
	return f, false, false, nil
}
