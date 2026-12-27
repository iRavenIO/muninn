package data

import (
	"io"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// stored is the newest version of a file as it lies in the space.
func (w *world) stored(file string) string {
	w.t.Helper()
	a, err := w.h.Gate.Resolve(w.t.Context(), credential.Caller{Kind: credential.User, User: w.user}, "me", true)
	require.NoError(w.t, err)
	rd, err := a.Read(w.t.Context(), who.Opening{File: file})
	require.NoError(w.t, err)
	st, err := rd.State(w.t.Context())
	require.NoError(w.t, err)
	from, _, err := rd.Open(w.t.Context(), file, st.Files[file].Newest())
	require.NoError(w.t, err)
	defer func() { _ = from.Close() }()
	b, err := io.ReadAll(from)
	require.NoError(w.t, err)
	return string(b)
}

// A note that an editor saved with a byte order mark is an item like any other, and a change keeps the mark.
func TestPatch_NoteWithByteOrderMark(t *testing.T) {
	w := newWorld(t)
	id := ids.New(domain.MemoryPrefix)
	file := w.write(w.user, "me", "memory/2026/03/"+id+".md", "\ufeff---\nid: "+id+"\nkind: fact\nown: mine\n---\nthe text")
	got := w.do(w.token, "GET", "me/memory/"+id, "")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, "the text", got.json(t)["text"])
	got = w.do(w.token, "PATCH", "me/memory/"+id, `{"kind":"note","base":1}`)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, "the text", got.json(t)["text"])
	note := w.stored(file)
	require.True(t, strings.HasPrefix(note, "\ufeff---\nid: "+id+"\nkind: note\nown: mine\n"), "%q", note)
	require.True(t, strings.HasSuffix(note, "---\nthe text"), "%q", note)
}

// When an item was made is the time of its first version, which a writer of the file cannot say otherwise.
func TestMemory_TimeIsNotTakenFromTheText(t *testing.T) {
	w := newWorld(t)
	id := ids.New(domain.MemoryPrefix)
	w.write(w.user, "me", "memory/2026/03/"+id+".md", "---\nid: "+id+"\nat: 1999-01-01T00:00:00Z\n---\nforged")
	got := w.do(w.token, "GET", "me/memory/"+id, "")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, "2026-03-01T12:00:00.000Z", got.json(t)["at"])
}

// Of two files that say one id, recall knows the one that GET answers and no other.
func TestRecall_SecondFileOfOneID(t *testing.T) {
	w := newWorld(t)
	m := w.remember(map[string]any{"text": "pear"})
	id := m["id"].(string)
	w.write(w.user, "me", "memory/other/"+id+".md", "---\nid: "+id+"\n---\napple")
	w.catchUp()
	require.NotContains(t, recalled(t, w.post("me/memory/recall", map[string]any{"q": "apple"})), "apple")
	require.Equal(t, []string{"pear"}, recalled(t, w.post("me/memory/recall", map[string]any{"q": "pear"})))
}
