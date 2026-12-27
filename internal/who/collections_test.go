package who

import (
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

const searching = "POST /muninn/v1/spaces/{space}/collections/{id}/query"

// collections makes a user's space with two collections and a note, and gives the newest versions by path.
func (w *world) collections(user string) map[string]*domain.File {
	w.t.Helper()
	w.filled(user, "a private note")
	a, err := w.gate().Resolve(w.t.Context(), signedIn(user), "me", true)
	require.NoError(w.t, err)
	wr, err := a.Write()
	require.NoError(w.t, err)
	_, _, err = wr.Commit(w.t.Context(), []space.Change{put("a.vec/collection.json", "A"), put("a.vec/one", "a1"),
		put("b.vec/collection.json", "B"), put("b.vec/one", "b1")}, space.InCollections)
	require.NoError(w.t, err)
	st, err := wr.State(w.t.Context())
	require.NoError(w.t, err)
	out := map[string]*domain.File{}
	for _, f := range st.Files {
		out[f.Path] = f
	}
	return out
}

func kept(t *testing.T, r *Reader, f *domain.File) (string, error) {
	t.Helper()
	body, err := r.OpenKept(t.Context(), f.Versions[len(f.Versions)-1])
	if err != nil {
		return "", err
	}
	defer func() { _ = body.Close() }()
	b, err := io.ReadAll(body)
	return string(b), err
}

// A member's opening of collections gives what they are, and of the one that the record names all its files.
func TestCollections_AMemberGetsWhatTheRecordSays(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	files := w.collections(u)
	m := member("owner")

	list, err := open(w.gate(), m, u, Opening{Route: searching, Query: "collection"})
	require.NoError(t, err)
	for path, want := range map[string]string{"a.vec/collection.json": "A", "b.vec/collection.json": "B"} {
		got, err := kept(t, list, files[path])
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	for _, path := range []string{"a.vec/one", "b.vec/one", "notes/private.md"} {
		_, err := kept(t, list, files[path])
		require.Equal(t, "forbidden", code(err), path)
		_, _, err = list.Open(t.Context(), files[path].ID, 0)
		require.Equal(t, "forbidden", code(err), path)
	}

	one, err := open(w.gate(), m, u, Opening{Route: searching, Query: "collection", File: files["a.vec/collection.json"].ID})
	require.NoError(t, err)
	st, err := one.State(t.Context())
	require.NoError(t, err)
	var seen []string
	for _, f := range st.Files {
		seen = append(seen, f.Path)
	}
	slices.Sort(seen)
	require.Equal(t, []string{"a.vec/collection.json", "a.vec/one"}, seen)
	got, err := kept(t, one, files["a.vec/one"])
	require.NoError(t, err)
	require.Equal(t, "a1", got)
	for _, path := range []string{"b.vec/one", "b.vec/collection.json", "notes/private.md"} {
		_, err := kept(t, one, files[path])
		require.Equal(t, "forbidden", code(err), path)
	}

	rec := records(t, w, u)
	require.Len(t, rec, 2)
	named := 0
	for _, r := range rec {
		require.Equal(t, "collection", *r.Query)
		if r.File != nil {
			named++
			require.Equal(t, files["a.vec/collection.json"].ID, *r.File)
		}
	}
	require.Equal(t, 1, named)

	// An opening of something else gives nothing of a collection beside the file it names.
	note, err := open(w.gate(), m, u, Opening{Route: route, File: files["notes/private.md"].ID})
	require.NoError(t, err)
	_, err = kept(t, note, files["a.vec/one"])
	require.Equal(t, "forbidden", code(err))
	// A file that is no collection is not opened as one.
	note, err = open(w.gate(), m, u, Opening{Route: searching, Query: "collection", File: files["notes/private.md"].ID})
	require.Equal(t, "file_not_found", code(err))
	require.Nil(t, note)
}

// The right is asked about again while a query runs, also when it reads several segments at once.
func TestCollections_TheRightEnds(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	files := w.collections(u)
	r, err := open(w.gate(), member("owner"), u, Opening{Route: searching, Query: "collection", File: files["a.vec/collection.json"].ID})
	require.NoError(t, err)
	var all sync.WaitGroup
	for range 8 {
		all.Go(func() {
			if got, err := kept(t, r, files["a.vec/one"]); err != nil || got != "a1" {
				t.Errorf("%q %v", got, err)
			}
		})
	}
	all.Wait()
	w.mode = "never"
	w.clock.Add(2 * againAfter)
	_, err = kept(t, r, files["a.vec/one"])
	require.Equal(t, "content_closed", code(err))
}

func TestCollections_ReadersOfTheirOwn(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	files := w.collections(u)
	for _, c := range []credential.Caller{signedIn(u), ownKey(u, "muninn.user"), actingKey(u, "muninn.user")} {
		r, err := open(w.gate(), c, u, Opening{Route: searching, Query: "collection"})
		require.NoError(t, err)
		require.Equal(t, u, r.Owner())
		got, err := kept(t, r, files["b.vec/one"])
		require.NoError(t, err)
		require.Equal(t, "b1", got)
	}
	require.Empty(t, records(t, w, u))
	a, err := w.gate().Resolve(t.Context(), signedIn(u), "me", true)
	require.NoError(t, err)
	wr, err := a.Write()
	require.NoError(t, err)
	got, err := kept(t, &wr.Reader, files["b.vec/one"])
	require.NoError(t, err)
	require.Equal(t, "b1", got)

	n, _, err := wr.Commit(t.Context(), []space.Change{put("c", "c")}, space.IdempotentAs("k", "asked"))
	require.NoError(t, err)
	again, _, found, err := wr.Repeated(t.Context(), "k", "asked")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, n, again)
	// The key is the author's: another key of the user has not used it.
	other, err := w.gate().Resolve(t.Context(), actingKey(ids.New("usr"), "muninn.user"), "me", true)
	require.Error(t, err)
	require.False(t, other.CanWrite())
}
