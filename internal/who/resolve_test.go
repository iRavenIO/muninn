package who

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/stretchr/testify/require"
)

var errorsAs = func(err error, target any) bool { return errors.As(err, target) }

func (w *world) madeShared(everyone bool, read, write []string) string {
	w.t.Helper()
	id := ids.New("spc")
	w.shared[id] = domain.SharedSpace{ID: id, Everyone: everyone, Read: read, Write: write}
	sid, err := space.NewID(w.tenant, id)
	require.NoError(w.t, err)
	_, err = w.gate().Creator.Create(w.t.Context(), sid)
	require.NoError(w.t, err)
	return id
}

func TestResolve_Table(t *testing.T) {
	w := newWorld(t)
	u, other := w.user("grp_a"), w.user()
	w.filled(u, "x")
	w.filled(other, "x")
	open := w.madeShared(true, nil, []string{"grp_w"})
	closed := w.madeShared(false, []string{"grp_a"}, []string{"grp_w"})
	// in is a signed-in user whose token and published record name the groups.
	in := func(groups ...string) credential.Caller { return signedIn(w.user(groups...), groups...) }
	const (
		nothing = "-"
		numbers = "n"
		read    = "r"
		write   = "rw"
		logged  = "r, recorded"
	)
	for _, c := range []struct {
		name    string
		caller  credential.Caller
		ref     string
		content bool
		want    string
	}{
		// me
		{"token, me", signedIn(u), "me", true, write},
		{"own key, me", ownKey(u, "muninn.user"), "me", true, write},
		{"acting key, me", actingKey(u, "muninn.user"), "me", true, write},
		{"application with the scope, me", app(u, "muninn.user"), "me", true, write},
		{"application without the scope", app(u, "openid"), "me", true, nothing},
		{"own key without the scope", ownKey(u, "huginn.call"), "me", true, nothing},
		{"acting key without the scope", actingKey(u, "muninn.shared.read"), "me", true, nothing},
		{"installation key, me", installationKey("muninn.user", credential.ActForUser), "me", true, nothing},
		// the user's own id
		{"token, own id", signedIn(u), u, true, write},
		{"own key, own id", ownKey(u, "muninn.user"), u, true, write},
		{"member, own id", credential.Caller{Kind: credential.User, User: u, Role: "owner"}, u, true, write},
		// a member
		{"reader, numbers", member("reader"), u, false, numbers},
		{"reader, content", member("reader"), u, true, "forbidden"},
		{"developer, content", member("developer"), u, true, "forbidden"},
		{"owner, numbers", member("owner"), u, false, numbers},
		{"owner, content", member("owner"), u, true, logged},
		{"a role that is none", member("guest"), u, false, nothing},
		// anyone else
		{"another user", signedIn(other), u, true, nothing},
		{"another user, numbers", signedIn(other), u, false, nothing},
		{"another user's own key", ownKey(other, "muninn.user"), u, true, nothing},
		{"acting key for another", actingKey(other, "muninn.user"), u, true, nothing},
		{"a member's own key on another", ownKey(member("owner").User, "muninn.user", "muninn.content.read"), u, true, nothing},
		{"a member's application", app(member("owner").User, "muninn.user"), u, false, nothing},
		{"installation key on a user", installationKey("muninn.user", "muninn.content.read", "muninn.spaces.read"), u, true, nothing},
		{"internal caller", credential.Caller{Kind: credential.Internal}, u, false, nothing},
		{"anonymous", credential.Caller{Kind: credential.Anonymous}, "me", true, "missing_credentials"},
		{"not a ref", signedIn(u), "../x", true, nothing},
		{"another kind of id", signedIn(u), ids.New("fil"), true, nothing},
		// a shared space: users by their groups
		{"user, all_users", signedIn(other), open, true, read},
		{"user in the write group", in("grp_w"), open, true, write},
		{"user in the read group", in("grp_a"), closed, true, read},
		{"user in read and write", in("grp_a", "grp_w"), closed, true, write},
		{"user in the write group only", in("grp_w"), closed, true, nothing},
		{"user in neither", signedIn(other), closed, true, nothing},
		{"own key, by the user's published groups", ownKey(u, "muninn.user"), closed, true, read},
		{"own key without muninn.user", ownKey(u, "muninn.shared.read"), open, true, nothing},
		{"application", app(u, "muninn.user"), open, true, nothing},
		// members by role
		{"reader role", member("reader"), closed, true, read},
		{"developer role", member("developer"), closed, true, write},
		// installation keys by scope
		{"key, read", installationKey("muninn.shared.read"), closed, true, read},
		{"key, read and write", installationKey("muninn.shared.read", "muninn.shared.write"), closed, true, write},
		{"key, write alone", installationKey("muninn.shared.write"), closed, true, nothing},
		{"key, no scope", installationKey("muninn.user"), open, true, nothing},
		// a key that names a user: its scope and the user's groups
		{"acting key, both", credential.Caller{Kind: credential.Key, Key: "k", User: u, Groups: []string{"grp_a"},
			Scopes: []string{credential.ActForUser, "muninn.shared.read", "muninn.shared.write"}}, closed, true, read},
		{"acting key, no scope", actingKey(u, "muninn.user"), open, true, nothing},
		{"acting key, not the user's group", actingKey(other, "muninn.shared.read"), closed, true, nothing},
		{"a shared space that is not there", member("owner"), ids.New("spc"), true, nothing},
	} {
		a, err := w.gate().Resolve(t.Context(), c.caller, c.ref, c.content)
		got := ""
		switch {
		case code(err) == "space_not_found":
			got = nothing
		case err != nil:
			got = code(err)
		case a.CanRead() && a.CanWrite():
			got = write
		case a.CanRead() && a.Records():
			got = logged
		case a.CanRead():
			got = read
		default:
			got = numbers
		}
		require.Equal(t, c.want, got, c.name)
		if err != nil {
			continue
		}
		// What is not allowed cannot be had.
		_, werr := a.Write()
		require.Equal(t, a.CanWrite(), werr == nil, c.name)
		_, rerr := a.Read(t.Context(), Opening{Route: route})
		require.Equal(t, a.CanRead(), rerr == nil, c.name)
		_, nerr := a.Numbers(t.Context())
		require.NoError(t, nerr, c.name)
	}
}

func TestAccess_ZeroValue_AllowsNothing(t *testing.T) {
	var a Access
	require.False(t, a.CanRead() || a.CanWrite())
	_, err := a.Read(t.Context(), Opening{Route: route})
	require.Error(t, err)
	_, err = a.Write()
	require.Error(t, err)
	_, err = a.Numbers(t.Context())
	require.Error(t, err)
}

func TestKeyWithoutUser_ReachesNoUserSpace(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	w.filled(u, "x")
	k := installationKey("muninn.user", "muninn.shared.read", "muninn.shared.write", "muninn.content.read",
		"muninn.spaces.read", credential.ActForUser)
	before := len(w.mem.under(""))
	for _, ref := range []string{"me", u, w.user()} {
		for _, content := range []bool{true, false} {
			_, err := w.gate().Resolve(t.Context(), k, ref, content)
			require.Equal(t, "space_not_found", code(err))
		}
	}
	require.Len(t, w.mem.under(""), before)
}

func TestPublishedRecordMissing_ReachesNothing(t *testing.T) {
	w := newWorld(t)
	u := w.user("grp_a")
	w.filled(u, "x")
	open := w.madeShared(true, nil, nil)
	delete(w.users.m, u) // suspended or removed
	for _, c := range []credential.Caller{ownKey(u, "muninn.user"), actingKey(u, "muninn.user", "muninn.shared.read"),
		app(u, "muninn.user")} {
		for _, ref := range []string{"me", u, open} {
			_, err := w.gate().Resolve(t.Context(), c, ref, true)
			require.Equal(t, "space_not_found", code(err), "%v %s", c.Scopes, ref)
		}
	}
	// A cache that cannot say is not a yes.
	w.users.m[u] = credential.Published{}
	w.users.err = errCache()
	_, err := w.gate().Resolve(t.Context(), ownKey(u, "muninn.user"), "me", true)
	require.Equal(t, "cache_unavailable", code(err))
}

func TestFirstUse_OnlyForAUserWhoIsThere(t *testing.T) {
	w := newWorld(t)
	stranger, u := ids.New("usr"), w.user()
	for name, c := range map[string]credential.Caller{"token of a user not published": signedIn(stranger),
		"own key": ownKey(stranger, "muninn.user")} {
		_, err := w.gate().Resolve(t.Context(), c, "me", true)
		require.Equal(t, "space_not_found", code(err), name)
	}
	for _, c := range []credential.Caller{signedIn(w.user()), installationKey("muninn.user"), member("owner"), member("reader")} {
		for _, content := range []bool{true, false} {
			_, err := w.gate().Resolve(t.Context(), c, u, content)
			require.Error(t, err)
		}
	}
	require.Empty(t, w.mem.objects, "reading somebody's id creates nothing")
	_, err := w.gate().Resolve(t.Context(), signedIn(u), "me", false)
	require.NoError(t, err)
	require.Len(t, w.mem.under("/space"), 1)
	require.Len(t, w.queue.Sent("odin.muninn.space.created"), 1)
}

func TestFirstUse_OneHeader_ManyAtOnce(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	var wg sync.WaitGroup
	for range 20 {
		g := w.gate()
		wg.Go(func() {
			a, err := g.Resolve(context.Background(), signedIn(u), "me", true)
			if err == nil {
				_, err = a.Numbers(context.Background())
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.Len(t, w.mem.under("/space"), 1)
}

// answer is what a caller sees of an error, without the request's own id.
func answer(err error) (int, string) {
	rec := httptest.NewRecorder()
	httpx.WriteError(rec, httptest.NewRequest(http.MethodGet, "/", nil), err)
	return rec.Code, regexp.MustCompile(`rqs_[0-9a-z]+`).ReplaceAllString(rec.Body.String(), "")
}

func TestNotVisible_404(t *testing.T) {
	w := newWorld(t)
	there, asker := w.user(), w.user()
	w.filled(there, "x")
	hidden := w.madeShared(false, []string{"grp_a"}, nil)
	var logs bytes.Buffer
	logx.Setup(&logs, "store", true)
	defer logx.Setup(io.Discard, "", false)
	try := func(c credential.Caller, ref string, content bool) (int, string, string) {
		logs.Reset()
		_, err := w.gate().Resolve(t.Context(), c, ref, content)
		status, body := answer(err)
		return status, body, regexp.MustCompile(`"time":"[^"]*",`).ReplaceAllString(logs.String(), "")
	}
	status, body, log := try(signedIn(asker), there, true)
	require.Equal(t, http.StatusNotFound, status)
	for _, c := range []struct {
		caller  credential.Caller
		ref     string
		content bool
	}{
		{signedIn(asker), ids.New("usr"), true}, {signedIn(asker), there, false}, {signedIn(asker), hidden, true},
		{signedIn(asker), ids.New("spc"), true}, {signedIn(asker), "nonsense", true},
		{member("owner"), ids.New("usr"), true}, {member("reader"), ids.New("usr"), false},
		{app(asker), "me", true}, {installationKey(), there, true},
	} {
		s, b, l := try(c.caller, c.ref, c.content)
		require.Equal(t, []any{status, body, log}, []any{s, b, l}, c.ref)
	}
	// A member without the right to content is told the same of a space that is there and one that is not.
	s1, b1, l1 := try(member("reader"), there, true)
	s2, b2, l2 := try(member("reader"), ids.New("usr"), true)
	require.Equal(t, []any{s1, b1, l1}, []any{s2, b2, l2})
}

func TestMemberNeverWrites(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	file := w.filled(u, "x")
	for _, mode := range []string{"logged", "consent", "never"} {
		w.mode = mode
		for _, role := range []string{"reader", "developer", "owner"} {
			m := member(role)
			w.consents.rows = []domain.AccessRequest{{ID: ids.New("grt"), User: u, Member: m.User, State: domain.Granted,
				Until: w.clock.Now().Add(100 * hour)}}
			for _, c := range []credential.Caller{m, ownKey(m.User, "muninn.user", "muninn.content.read"),
				app(m.User, "muninn.user")} {
				for _, content := range []bool{true, false} {
					a, err := w.gate().Resolve(t.Context(), c, u, content)
					if err != nil {
						continue
					}
					require.False(t, a.CanWrite())
					_, err = a.Write()
					require.Error(t, err)
				}
			}
		}
	}
	// A reader of a member cannot be turned into a writer: the type has no way to write.
	w.mode = "logged"
	r, err := open(w.gate(), member("owner"), u, Opening{Route: route, File: file})
	require.NoError(t, err)
	_, isWriter := any(r).(interface {
		Commit(context.Context, []space.Change, ...space.Option) (uint64, []domain.Result, error)
	})
	require.False(t, isWriter)
}

func TestWriter_AuthorComesFromTheDecision(t *testing.T) {
	w := newWorld(t)
	u := w.user("grp_w")
	dev := member("developer")
	sp := w.madeShared(true, nil, []string{"grp_w"})
	key, acting := ownKey(u, "muninn.user"), actingKey(u, "muninn.user")
	for i, c := range []struct {
		caller    credential.Caller
		ref, want string
	}{
		{signedIn(u), "me", "user"}, {app(u, "muninn.user"), "me", "user"}, {key, "me", "key:" + key.Key},
		{acting, "me", "key:" + acting.Key}, {dev, sp, "member:" + dev.User}, {signedIn(u, "grp_w"), sp, "user:" + u},
	} {
		a, err := w.gate().Resolve(t.Context(), c.caller, c.ref, true)
		require.NoError(t, err)
		wr, err := a.Write()
		require.NoError(t, err)
		_, res, err := wr.Commit(t.Context(), []space.Change{put(ids.New("x"), "x")})
		require.NoError(t, err, i)
		st, err := wr.State(t.Context())
		require.NoError(t, err)
		require.Equal(t, c.want, st.Files[res[0].File].Versions[0].Author)
		// Only Muninn itself removes versions and records templates.
		for _, op := range []string{domain.OpDrop, domain.OpTemplate} {
			_, _, err = wr.Commit(t.Context(), []space.Change{{Op: op, FileID: res[0].File, Versions: []int{1},
				TemplateID: ids.New("tpl"), Version: 1}})
			require.Equal(t, "invalid_request", code(err), op)
		}
	}
}

// The services that answer callers have no way to a space but the gate.
func TestOnlyTheGateOpensSpaces(t *testing.T) {
	forbidden := map[string]bool{"Spaces": true, "Creator": true, "ReadHeader": true, "NewID": true, "CacheLock": true,
		"Space": true}
	allowed := map[string]bool{"space": true, "who": true, "index": true, "app": true}
	seen := 0
	require.NoError(t, filepath.WalkDir("..", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		pkg := strings.Split(filepath.ToSlash(p), "/")[1]
		if allowed[pkg] {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		require.NoError(t, err)
		seen++
		ast.Inspect(f, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok {
				if x, ok := s.X.(*ast.Ident); ok && x.Name == "space" && forbidden[s.Sel.Name] {
					t.Errorf("%s uses space.%s: a space comes only out of who.Gate", p, s.Sel.Name)
				}
			}
			return true
		})
		for _, i := range f.Imports {
			require.NotContains(t, i.Path.Value, "internal/seal", p)
		}
		return nil
	}))
	require.Positive(t, seen)
	_, err := filepath.Glob("../store/routes.go")
	require.NoError(t, err)
	require.FileExists(t, "../store/routes.go")
}
