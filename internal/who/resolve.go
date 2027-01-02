// Package who decides who may do what with a space. A space is read or written only
// through what its decision gives out.
package who

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/ledger"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"
)

// The permissions and scopes that the decision reads.
const (
	scopeUser    = "muninn.user"
	sharedRead   = "muninn.shared.read"
	sharedWrite  = "muninn.shared.write"
	spacesRead   = "muninn.spaces.read"
	contentRead  = "muninn.content.read"
	spaceCreated = "odin.muninn.space.created"
)

// Users reads what Heimdall publishes of a user. *credential.Verifier is one.
type Users interface {
	Published(ctx context.Context, user string) (credential.Published, bool, error)
}

// SharedSpaces reads the shared spaces; a deleted one is not found.
type SharedSpaces interface {
	Get(ctx context.Context, id string) (domain.SharedSpace, bool, error)
	// List gives every shared space that is not deleted, by name.
	List(ctx context.Context) ([]domain.SharedSpace, error)
}

// Gate is the one place that decides.
type Gate struct {
	Spaces  *space.Spaces
	Creator *space.Creator
	Users   Users
	Shared  SharedSpaces
	// Table is what shared spaces are made and changed in, Groups the groups that are there.
	Table  SharedTable
	Groups Groups
	// Templates is what a new space can start from, Files what makes the files of a template.
	Templates Templates
	Files     TemplateFiles
	Consents  Consents
	// WriteOld says that a copy of the release before may still run, as version.Forms does; nil is no.
	WriteOld func(context.Context) bool
	Deleted  DeletedUsers
	Orders   Orders
	// Views is the sections of the safe; TableSchema says what the table of a template's statements holds, and
	// DefaultLanguage is the language that the title of a section must have.
	actives actives
	// CatchUpRate is muninn.templates.catchup_per_second.
	CatchUpRate     func() int64
	Views           Views
	TableSchema     func(ctx context.Context, statements []string) (sqlbox.Schema, error)
	DefaultLanguage func(ctx context.Context) string
	// Ledger is told who can reach a shared space, and of each space that is erased.
	Ledger  ledger.Ledger
	Queue   queue.Publisher
	Clock   clock.Clock
	Tenant  string
	BaseURL string
	// MembersAccess is muninn.members.access, ConsentHours muninn.members.consent_hours; both are read at each use.
	MembersAccess func() string
	ConsentHours  func() int64
	// Life is the service's: with it end the makings of spaces that still run. nil is no end but their own.
	Life context.Context

	patience, within time.Duration // of a making; 0 means makingPatience and makingWithin
	makingMu         sync.Mutex
	makings          map[string]*making // those that run, by the owner of the space
	running          sync.WaitGroup
	failures         atomic.Int64
	// How many deleted users waited at the last sweep, and how long the oldest, as a time.Duration.
	deleting, deletingFor atomic.Int64

	livingMu sync.Mutex
	living   map[string]time.Time // users who were not deleted when the table was asked, and until when that is believed

	mu      sync.Mutex
	missing map[string]time.Time // groups a sweep has found missing, and since when
	failing map[string]attempt   // shared spaces that a sweep could not finish, and when it tries again
}

// Access is a decision about one caller and one space. The zero value allows nothing.
type Access struct{ d *decision }

// decision is made by Resolve alone.
type decision struct {
	g      *Gate
	space  *space.Space
	owner  string // the user's id or the shared space's id
	kind   string
	author string
	member string // set when a member looks into a user's space
	read   bool
	write  bool
}

// CanRead says that content may be read.
func (a Access) CanRead() bool { return a.d != nil && a.d.read }

// CanWrite says that content may be written.
func (a Access) CanWrite() bool { return a.d != nil && a.d.write }

// Records says that opening the content is written to the access record first.
func (a Access) Records() bool { return a.d != nil && a.d.read && a.d.member != "" }

// Numbers is what of a space needs no right to its content.
type Numbers struct {
	Kind         string
	Files        int
	Bytes, Limit int64
	Head         uint64
	// Changed is when the newest version was written or a file went to the trash; zero for a space without files.
	Changed  time.Time
	Template domain.TemplateRef
}

// Numbers counts the space.
func (a Access) Numbers(ctx context.Context) (Numbers, error) {
	if a.d == nil {
		return Numbers{}, forbidden()
	}
	st, err := a.d.space.State(ctx)
	if err != nil {
		return Numbers{}, err
	}
	n := Numbers{Kind: a.d.kind, Bytes: st.Bytes, Head: st.Head, Template: st.Template,
		Limit: a.d.g.Spaces.Limits(a.d.kind == "shared").SpaceBytes}
	counted := st.Numbers()
	n.Files = counted.Files
	if counted.ChangedAt != nil {
		n.Changed = *counted.ChangedAt
	}
	return n, nil
}

func forbidden() error { return errs.New("forbidden") }

// notVisible is the one answer for what is not there and what the caller may not see. Nothing is logged with it.
func notVisible() error { return errs.New("space_not_found") }

// Resolve decides what the caller may do with the space ref names: "me", a user's id or a shared space's id.
// needContent is false for a route that answers numbers only.
func (g *Gate) Resolve(ctx context.Context, c credential.Caller, ref string, needContent bool) (Access, error) {
	switch c.Kind {
	case credential.User, credential.Key:
	case credential.Run:
		// A run reaches the space of its own user and no other.
		if c.User == "" || ref != "me" && ref != c.User {
			return Access{}, notVisible()
		}
	case credential.Anonymous, "":
		return Access{}, errs.New("missing_credentials")
	default:
		return Access{}, notVisible()
	}
	if c.User != "" {
		// A token outlives the user for a while.
		if err := g.alive(ctx, c.User); err != nil {
			return Access{}, err
		}
	}
	switch {
	case ref == "me" && c.User != "":
		return g.userSpace(ctx, c, c.User, needContent)
	case ids.Valid(ref, domain.UserPrefix):
		return g.userSpace(ctx, c, ref, needContent)
	case ids.Valid(ref, domain.SpacePrefix):
		return g.sharedSpace(ctx, c, ref)
	}
	return Access{}, notVisible()
}

// published gives the user's published record. Without one there is nothing: the user is gone or suspended.
func (g *Gate) published(ctx context.Context, user string) (credential.Published, error) {
	p, found, err := g.Users.Published(ctx, user)
	if err != nil {
		return p, err
	}
	if !found {
		return p, notVisible()
	}
	return p, nil
}

// firstParty is the user's own sign-in: no key and no other application.
func firstParty(c credential.Caller) bool { return c.Kind == credential.User && !c.App && c.User != "" }

func (g *Gate) userSpace(ctx context.Context, c credential.Caller, owner string, needContent bool) (Access, error) {
	d := &decision{g: g, owner: owner, kind: "user"}
	own := c.User == owner && (c.Kind == credential.User || c.Kind == credential.Key || c.Kind == credential.Run)
	switch {
	case own:
		if !firstParty(c) {
			// An application, the user's own key, a key that acts for the user, or a run.
			if !slices.Contains(c.Scopes, scopeUser) {
				return Access{}, notVisible()
			}
			if _, err := g.published(ctx, owner); err != nil {
				return Access{}, err
			}
		}
		d.read, d.write, d.author = true, true, "user"
		if c.Kind == credential.Key {
			d.author = "key:" + c.Key
		}
	case firstParty(c) && authz.RoleHolds(c.Role, spacesRead):
		d.member = c.User
		if needContent {
			// Before the header is looked at, so that a refusal says nothing about what is there.
			if !authz.RoleHolds(c.Role, contentRead) {
				return Access{}, forbidden()
			}
			if _, err := g.allowed(ctx, owner, c.User); err != nil {
				return Access{}, err
			}
			d.read = true
		}
		if err := g.alive(ctx, owner); err != nil {
			return Access{}, err
		}
	default:
		return Access{}, notVisible()
	}
	id, err := space.NewID(g.Tenant, owner)
	if err != nil {
		return Access{}, notVisible()
	}
	h, err := space.ReadHeader(ctx, g.Spaces.Objects, id)
	whole := false
	if err == nil {
		d.space = g.Spaces.Space(id, h)
		whole, err = d.space.Whole(ctx, h)
	} else if errs.Is(err, "not_found") {
		err = nil
	}
	if err != nil {
		return Access{}, err
	}
	if !whole {
		// Not there, or begun and not finished. To anybody but its owner that is the same.
		if !own {
			return Access{}, notVisible()
		}
		h, err = g.once(ctx, owner, func(ctx context.Context) (space.Header, error) { return g.makeUser(ctx, id) })
		if err != nil {
			return Access{}, err
		}
		d.space = g.Spaces.Space(id, h)
	} else if own || d.write {
		if err := g.opened(ctx, id, h); err != nil {
			return Access{}, err
		}
	}
	return Access{d}, nil
}

func (g *Gate) tellMade(ctx context.Context, user string) {
	g.tell(ctx, spaceCreated, queue.Actor{Kind: "user", ID: user}, user, map[string]any{"space": user})
}

// tell publishes an event of ids only. That it fails changes no answer.
func (g *Gate) tell(ctx context.Context, subject string, actor queue.Actor, id string, data any) {
	if err := g.Queue.Publish(ctx, subject, actor, data); err != nil {
		logx.Event(ctx, "muninn.event.not_told", logx.ID(id), logx.ErrorKind("queue"))
	}
}

// allowed says why a member may open a user's content now: the basis of the record and, for consent, the grant.
// What cannot be known is a no.
func (g *Gate) allowed(ctx context.Context, owner, member string) (basis, error) {
	switch g.MembersAccess() {
	case domain.AccessLogged:
		return basis{domain.AccessLogged, ""}, nil
	case domain.AccessConsent:
		grant, live, err := g.Consents.Live(ctx, owner, member, g.Clock.Now())
		if err != nil {
			return basis{}, err
		}
		if !live {
			return basis{}, errs.New("consent_needed")
		}
		return basis{domain.AccessConsent, grant}, nil
	}
	return basis{}, errs.New("content_closed")
}

type basis struct{ name, grant string }

func anyOf(have, want []string) bool {
	return slices.ContainsFunc(have, func(s string) bool { return slices.Contains(want, s) })
}

func (g *Gate) sharedSpace(ctx context.Context, c credential.Caller, ref string) (Access, error) {
	s, found, err := g.Shared.Get(ctx, ref)
	if err != nil {
		return Access{}, err
	}
	if !found {
		return Access{}, notVisible()
	}
	d := &decision{g: g, owner: ref, kind: "shared"}
	if d.read, d.write, d.author, err = g.sharedRights(ctx, c, s); err != nil {
		return Access{}, err
	}
	if !d.read {
		return Access{}, notVisible()
	}
	id, err := space.NewID(g.Tenant, ref)
	if err != nil {
		return Access{}, notVisible()
	}
	h, err := space.ReadHeader(ctx, g.Spaces.Objects, id)
	if errs.Is(err, "not_found") {
		// A shared space is made when it is added, never by a look at it.
		return Access{}, notVisible()
	}
	if err != nil {
		return Access{}, err
	}
	d.space = g.Spaces.Space(id, h)
	if whole, err := d.space.Whole(ctx, h); err != nil || !whole {
		if err == nil {
			err = notVisible()
		}
		return Access{}, err
	}
	if d.write {
		if err := g.opened(ctx, id, h); err != nil {
			return Access{}, err
		}
	}
	return Access{d}, nil
}

// sharedRights is what the caller may do with a shared space, and the author its writes would have.
func (g *Gate) sharedRights(ctx context.Context, c credential.Caller, s domain.SharedSpace) (read, write bool, author string, err error) {
	// byGroups is what a user with these groups may; writing needs reading.
	byGroups := func(groups []string) (bool, bool) {
		read := s.Everyone || anyOf(groups, s.Read)
		return read, read && anyOf(groups, s.Write)
	}
	switch {
	case c.Kind == credential.User && c.App:
		// Another application gets nothing. One of the installation's own reads what its user may, with the scope, and
		// never writes: the id of an application is public, so the mark proves little.
		if !c.OwnApp || c.User == "" || !slices.Contains(c.Scopes, scopeUser) {
			break
		}
		// Also of a space for all users: its token outlives the user's record for a while.
		if _, err = g.published(ctx, c.User); err != nil {
			return false, false, "", err
		}
		var groups []string
		if groups, err = g.ownGroups(ctx, c, s); err != nil {
			return false, false, "", err
		}
		read, _ = byGroups(groups)
	// No right of a manager is about a space: they have what their groups give, as somebody without a role.
	case c.Kind == credential.User && c.Role != "" && c.Role != credential.RoleManager:
		read = authz.RoleHolds(c.Role, sharedRead)
		write = read && authz.RoleHolds(c.Role, sharedWrite)
		author = "member:" + c.User
	case firstParty(c):
		var groups []string
		if groups, err = g.ownGroups(ctx, c, s); err != nil {
			return false, false, "", err
		}
		read, write = byGroups(groups)
		author = "user:" + c.User
	case c.Kind == credential.Key && c.User == "":
		read = slices.Contains(c.Scopes, sharedRead)
		write = read && slices.Contains(c.Scopes, sharedWrite)
		author = "key:" + c.Key
	case c.Kind == credential.Key:
		// The user's own key is the user; an installation key that names one needs its scope as well.
		scopeRead, scopeWrite := slices.Contains(c.Scopes, sharedRead), slices.Contains(c.Scopes, sharedWrite)
		if !slices.Contains(c.Scopes, credential.ActForUser) {
			scopeRead = slices.Contains(c.Scopes, scopeUser)
			scopeWrite = scopeRead
		}
		author = "key:" + c.Key
		if scopeRead {
			p, err := g.published(ctx, c.User)
			if err != nil {
				return false, false, "", err
			}
			groupRead, groupWrite := byGroups(p.Groups)
			read, write = groupRead, groupWrite && scopeWrite
		}
	}
	return read, write, author, nil
}

// ownGroups are the groups of a signed-in user that the token and the published record of the user both name: a
// token of before a group was removed, or before the user left it, gives nothing by it.
func (g *Gate) ownGroups(ctx context.Context, c credential.Caller, s domain.SharedSpace) ([]string, error) {
	if len(c.Groups) == 0 || len(s.Read)+len(s.Write) == 0 {
		return nil, nil
	}
	p, _, err := g.Users.Published(ctx, c.User)
	if err != nil {
		return nil, err
	}
	return without(c.Groups, func(id string) bool { return !slices.Contains(p.Groups, id) }), nil
}

// Listed is a space the caller may reach. ID is the user's id for the caller's own space.
type Listed struct {
	ID, Kind, Name string
	Read, Write    bool
}

// List gives the caller's own space, if it has one it may reach, and the shared spaces it may read. It makes none.
func (g *Gate) List(ctx context.Context, c credential.Caller) ([]Listed, error) {
	if c.Kind != credential.User && c.Kind != credential.Key {
		return nil, errs.New("missing_credentials")
	}
	out := []Listed{}
	if c.User != "" {
		own := firstParty(c)
		if !own && slices.Contains(c.Scopes, scopeUser) {
			_, err := g.published(ctx, c.User)
			if err != nil && !errs.Is(err, "space_not_found") {
				return nil, err
			}
			own = err == nil
		}
		if own {
			out = append(out, Listed{ID: c.User, Kind: "user", Name: "me", Read: true, Write: true})
		}
	}
	all, err := g.Shared.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range all {
		read, write, _, err := g.sharedRights(ctx, c, s)
		if errs.Is(err, "space_not_found") {
			continue
		}
		if err != nil {
			return nil, err
		}
		if read {
			out = append(out, Listed{ID: s.ID, Kind: "shared", Name: s.Name, Read: read, Write: write})
		}
	}
	return out, nil
}

// Opening says what a route is about to open, for the access record. It holds ids and fixed words only.
type Opening struct {
	Route string // the pattern of the route
	File  string // a file's id, or empty
	Path  string // instead of File, when the route names the file by its path; the record holds the id
	Query string // "", "sql", "search" or "collection"; "search" without a file opens the search index alone
	// Whole opens every file of the space, for the export. It names none.
	Whole bool
}

// Reader reads a space.
type Reader struct {
	d *decision
	// file is the only file a member's opening is about; named is false for one that is about no single file.
	file  string
	named bool
	whole bool
	// vectors is an opening of collections: of the one whose description the record names, or, when it names none, of
	// what each collection is.
	vectors    bool
	collection string
	// search is an opening of the search index: of the files that Muninn keeps for it, and of no other.
	search bool

	mu      sync.Mutex
	checked time.Time // when a member's right was asked about last
}

// ofCollection says whether the opening of collections is about the file at path.
func (r *Reader) ofCollection(path string) bool {
	switch c := domain.CollectionOf(path); {
	case !r.vectors || c == "":
		return false
	case r.named:
		return c == r.collection
	default:
		return strings.HasSuffix(path, "/"+domain.CollectionFile)
	}
}

// ofIndex says whether the file at path belongs to the search index.
func ofIndex(path string) bool {
	return path == domain.SearchFile || domain.CollectionOf(path) == domain.SearchCollection
}

// Read gives the reader of the space. For a member it returns only after the access record is written.
func (a Access) Read(ctx context.Context, o Opening) (*Reader, error) {
	d := a.d
	if d == nil || !d.read {
		return nil, forbidden()
	}
	r := &Reader{d: d, whole: o.Whole, vectors: o.Query == "collection",
		search: o.Query == "search" && o.File == "" && o.Path == "" && !o.Whole}
	if d.member == "" {
		return r, nil
	}
	if o.Route == "" || o.File != "" && (o.Path != "" || !ids.Valid(o.File, domain.FilePrefix)) ||
		o.Whole && (o.File != "" || o.Path != "") ||
		!slices.Contains([]string{"", "sql", "search", "collection"}, o.Query) {
		return nil, errs.New("internal_error")
	}
	// Asked again: a consent may have ended since the decision.
	why, err := d.g.allowed(ctx, d.owner, d.member)
	if err != nil {
		return nil, err
	}
	r.file, r.named = o.File, o.File != "" || o.Path != ""
	r.checked = d.g.Clock.Now()
	unknown := false
	if o.Path != "" {
		st, err := d.space.State(ctx)
		if err != nil {
			return nil, err
		}
		// A file is found by its path only as the path was written.
		r.file = st.ByPath[strings.ToLower(o.Path)]
		if f := st.Files[r.file]; f == nil || f.Path != o.Path {
			r.file = ""
		}
		unknown = r.file == ""
	}
	if r.vectors && r.named {
		st, err := d.space.State(ctx)
		if err != nil {
			return nil, err
		}
		if f := st.Files[r.file]; f != nil && strings.HasSuffix(f.Path, "/"+domain.CollectionFile) {
			r.collection = domain.CollectionOf(f.Path)
		}
		unknown = r.collection == ""
	}
	if err := d.g.record(ctx, d, o, r.file, why); err != nil {
		return nil, err
	}
	if unknown {
		// That the path is not there is something learnt about the content, so it is told after the record.
		return nil, errs.New("file_not_found")
	}
	return r, nil
}

// still asks again, before content is given to a member.
func (r *Reader) still(ctx context.Context) error {
	if r.d.member == "" {
		return nil
	}
	_, err := r.d.g.allowed(ctx, r.d.owner, r.d.member)
	return err
}

// State gives the space's state. The caller does not change it. A member whose opening names a file gets that file
// alone.
func (r *Reader) State(ctx context.Context) (*domain.State, error) {
	if err := r.still(ctx); err != nil {
		return nil, err
	}
	st, err := r.d.space.State(ctx)
	if err != nil || !r.named {
		return st, err
	}
	one := domain.NewState()
	one.Head = st.Head
	if r.vectors {
		for _, f := range st.Files {
			if r.ofCollection(f.Path) {
				if err := one.Add(f); err != nil {
					return nil, err
				}
			}
		}
		return one, nil
	}
	if f := st.Files[r.file]; f != nil {
		if err := one.Add(f); err != nil {
			return nil, err
		}
	}
	return one, nil
}

// version finds a version of a file that is there; 0 is the newest.
func (r *Reader) version(ctx context.Context, file string, version int) (domain.Version, error) {
	var none domain.Version
	if r.d.member != "" && (!r.named || file != r.file) {
		// The record does not say that this file was opened.
		return none, forbidden()
	}
	st, err := r.State(ctx)
	if err != nil {
		return none, err
	}
	f := st.Files[file]
	// The search index holds the text of every note: opened as one file, the record would say too little.
	if f == nil || domain.Own(f.Path) {
		return none, errs.New("file_not_found")
	}
	if version == 0 {
		version = f.Newest()
	}
	i := slices.IndexFunc(f.Versions, func(v domain.Version) bool { return v.N == version && !v.Removed })
	if i < 0 {
		return none, errs.New("file_not_found")
	}
	return f.Versions[i], nil
}

// Open gives the bytes of a version of a file; version 0 is the newest.
func (r *Reader) Open(ctx context.Context, file string, version int) (io.ReadCloser, domain.Version, error) {
	v, err := r.version(ctx, file, version)
	if err != nil {
		return nil, v, err
	}
	body, err := r.d.space.OpenObject(ctx, v.Object)
	return body, v, err
}

// OpenRange gives the bytes from to to (not with to) of a version that State shows.
func (r *Reader) OpenRange(ctx context.Context, file string, version int, from, to int64) (io.ReadCloser, error) {
	v, err := r.version(ctx, file, version)
	if err != nil {
		return nil, err
	}
	return r.d.space.OpenRange(ctx, v, from, to)
}

// againAfter is how often a member's right is asked about while the whole space is sent.
const againAfter = time.Second

// recent is still, asked at most once in againAfter.
func (r *Reader) recent(ctx context.Context) error {
	if r.d.member == "" {
		return nil
	}
	r.mu.Lock() // a query reads several segments at once
	defer r.mu.Unlock()
	if r.d.g.Clock.Now().Sub(r.checked) < againAfter {
		return nil
	}
	r.checked = r.d.g.Clock.Now()
	return r.still(ctx)
}

// OpenKept gives the bytes of a version that State showed, without reading the state again: an export is of the
// state it began with, and so is a query of a collection. Only these openings have it, and a member's opening of
// collections only for the files it is about. An opening of the search index has it for the index alone, whoever reads.
func (r *Reader) OpenKept(ctx context.Context, v domain.Version) (io.ReadCloser, error) {
	if !r.whole && !r.vectors && !r.search {
		return nil, forbidden()
	}
	if r.search || r.vectors && r.d.member != "" {
		st, err := r.d.space.State(ctx)
		if err != nil {
			return nil, err
		}
		file, _, _ := strings.Cut(strings.TrimPrefix(v.Object, "v/"), "/")
		if f := st.Files[file]; f == nil {
			return nil, errs.New("file_not_found")
		} else if r.search && !ofIndex(f.Path) || !r.search && !r.ofCollection(f.Path) {
			return nil, forbidden()
		}
	}
	if err := r.recent(ctx); err != nil {
		return nil, err
	}
	body, err := r.d.space.OpenObject(ctx, v.Object)
	if err != nil {
		return nil, err
	}
	return &allowed{body, ctx, r}, nil
}

// allowed reads as long as the reader may.
type allowed struct {
	io.ReadCloser
	ctx context.Context
	r   *Reader
}

func (a *allowed) Read(p []byte) (int, error) {
	if err := a.r.recent(a.ctx); err != nil {
		return 0, err
	}
	return a.ReadCloser.Read(p)
}

// Commits gives the commits after after up to to; head is the space's, for the answer when they are gone.
func (r *Reader) Commits(ctx context.Context, after, to, head uint64) ([]domain.Commit, error) {
	if err := r.still(ctx); err != nil {
		return nil, err
	}
	return r.d.space.Commits(ctx, after, to, head)
}

// Hint is the newest commit's number as the cache has it, if it has one.
func (r *Reader) Hint(ctx context.Context) (uint64, bool) { return r.d.space.Hint(ctx) }

// Writer reads and writes a space.
type Writer struct{ Reader }

// Write gives the writer of the space. No decision for a member over a user's space has one.
func (a Access) Write() (*Writer, error) {
	if a.d == nil || !a.d.write || a.d.member != "" {
		return nil, forbidden()
	}
	return &Writer{Reader{d: a.d, vectors: true}}, nil
}

// Area is the plain objects of the space, for the S3 door. An opening of one file, or of the search, has none.
func (r *Reader) Area() (*space.Area, error) {
	if r.named || r.vectors || r.search {
		return nil, forbidden()
	}
	return r.d.space.Area(), nil
}

// Area is the plain objects of the space, which the writer may change.
func (w *Writer) Area() *space.AreaWriter { return w.d.space.AreaWriter() }

// Author is who the commits of the writer are from.
func (w *Writer) Author() string { return w.d.author }

// Owner is the id of the space: a user's or a shared space's.
func (r *Reader) Owner() string { return r.d.owner }

// FileBytes is how large one file of the space may be.
func (w *Writer) FileBytes() int64 { return w.d.g.Spaces.Limits(w.d.kind == "shared").FileBytes }

// Repeated gives what the commit of an idempotency key of the writer did, if there is one. request is what
// space.IdempotentAs was told.
func (w *Writer) Repeated(ctx context.Context, key, request string) (uint64, []domain.Result, bool, error) {
	return w.d.space.Repeated(ctx, w.d.author, key, request)
}

// Forget removes the objects of files that a commit purged.
func (w *Writer) Forget(ctx context.Context, files []string) error {
	return w.d.space.RemoveFiles(ctx, files)
}

// Commit writes the changes, with the author the decision names. Removing versions and recording a template are
// Muninn's own.
func (w *Writer) Commit(ctx context.Context, changes []space.Change, opts ...space.Option) (uint64, []domain.Result, error) {
	for _, c := range changes {
		if c.Op == domain.OpDrop || c.Op == domain.OpTemplate {
			return 0, nil, errs.New("invalid_request")
		}
	}
	return w.d.space.Commit(ctx, w.d.author, changes, opts...)
}
