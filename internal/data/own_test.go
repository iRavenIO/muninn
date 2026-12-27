package data

import (
	"bytes"
	"mime/multipart"
	"net/textproto"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/stretchr/testify/require"
)

// The search index holds the text of every note. Moved to another place it would be a table that anybody of the space
// reads, and without it every text is paid for again: no route changes it, and none says its id.
func TestMuninnsOwnFiles_NobodyChangesThem(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	note := w.write(w.user, "me", "a.md", "apple")
	w.catchUp()
	a, err := w.h.Gate.Resolve(t.Context(), credential.Caller{Kind: credential.User, User: w.user}, "me", true)
	require.NoError(t, err)
	wr, err := a.Write()
	require.NoError(t, err)
	own := func() (*domain.State, []*domain.File) {
		rd, err := a.Read(t.Context(), who.Opening{Route: "test"})
		require.NoError(t, err)
		st, err := rd.State(t.Context())
		require.NoError(t, err)
		var out []*domain.File
		for _, f := range st.Files {
			if domain.Own(f.Path) {
				out = append(out, f)
			}
		}
		return st, out
	}
	before, files := own()
	require.GreaterOrEqual(t, len(files), 3, "the words, and the description and a segment of the vectors")
	require.NotEmpty(t, h.Calls())

	commit := func(changes string) (string, string) {
		var b bytes.Buffer
		m := multipart.NewWriter(&b)
		p, err := m.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="changes"`}})
		require.NoError(t, err)
		_, err = p.Write([]byte(changes))
		require.NoError(t, err)
		require.NoError(t, m.Close())
		return b.String(), m.FormDataContentType()
	}
	for _, f := range files {
		for _, name := range []string{f.ID, "path:" + strings.ReplaceAll(f.Path, "/", "%2F")} {
			at := "me/files/" + name
			for _, c := range [][3]string{
				{"POST", at + "/move", `{"path":"x.db","base":1}`}, {"DELETE", at, ""}, {"DELETE", at + "?purge=true", ""},
				{"POST", at + "/restore", `{"base":1}`}, {"POST", at + "/restore", `{"base":1,"version":1}`}, {"PUT", at, "x"},
				{"GET", at, ""}, {"GET", at + "/versions", ""},
				{"GET", "me/refs/" + name + "/out", ""}, {"GET", "me/refs/" + name + "/in", ""},
				{"POST", "me/collections/" + name + "/items", `{"items":[{"id":"a","vector":[1]}]}`},
				{"DELETE", "me/collections/" + name + "/items", `{"ids":["a"]}`}, {"DELETE", "me/collections/" + name, `{}`},
				{"GET", "me/collections/" + name, ""},
			} {
				got := w.do(w.token, c[0], c[1], c[2], "odin-base", "1")
				require.GreaterOrEqual(t, got.status, 400, "%s %s %s", c[0], c[1], got.body)
				require.Less(t, got.status, 500, "%s %s %s", c[0], c[1], got.body)
			}
		}
		for _, named := range []string{f.ID, f.Path} {
			for _, c := range []string{"exec", "query"} {
				got := w.do(w.token, "POST", "me/sql/"+c, `{"file":"`+named+`","base":1,"sql":"SELECT text FROM piece","statements":[{"sql":"DELETE FROM piece"}]}`)
				require.GreaterOrEqual(t, got.status, 400, "%s", got.body)
			}
		}
		for _, c := range []string{`{"op":"move","file":"` + f.ID + `","path":"x.db","base":1}`, `{"op":"delete","file":"` + f.ID + `","base":1}`,
			`{"op":"purge","file":"` + f.ID + `","base":1}`, `{"op":"restore","file":"` + f.ID + `","base":1}`} {
			body, kind := commit(`[` + c + `]`)
			got := w.do(w.token, "POST", "me/commits", body, "Content-Type", kind)
			require.Equal(t, "file_not_found", got.said(t), c)
		}
		// Below the routes: the one place that all of them pass. What looks after collections is refused as well.
		for _, c := range []space.Change{
			{Op: domain.OpPut, FileID: f.ID, Path: f.Path, Base: 1, Body: strings.NewReader("x"), Size: 1},
			{Op: domain.OpMove, FileID: f.ID, Path: "x.db", Base: 1}, {Op: domain.OpDelete, FileID: f.ID, Base: 1},
			{Op: domain.OpPurge, FileID: f.ID, Base: 1}, {Op: domain.OpRestore, FileID: f.ID, Base: 1},
			{Op: domain.OpDrop, FileID: f.ID, Versions: []int{1}},
			{Op: domain.OpPut, Path: "r.md", Body: strings.NewReader("x"), Size: 1, StatedRefs: []domain.Ref{{To: f.ID, How: domain.RefStated}}},
		} {
			_, _, err := wr.Commit(t.Context(), []space.Change{c}, space.InCollections)
			require.Error(t, err, c.Op)
		}
	}
	after, still := own()
	require.Equal(t, before.Head, after.Head, "nothing was changed")
	require.ElementsMatch(t, files, still)
	w.catchUp()
	require.Empty(t, h.Calls(), "nothing is paid for again")

	// The list of changes keeps its numbers and leaves out these files, also those that are gone since.
	known := map[string]bool{}
	for _, f := range files {
		known[f.ID] = true
	}
	require.Equal(t, 200, w.do(w.token, "DELETE", "me/files/"+note+"?purge=true", "", "odin-base", "1").status)
	w.catchUp()
	end, files := own()
	for _, f := range files {
		known[f.ID] = true
	}
	got := w.do(w.token, "GET", "me/changes?after=0&limit=200", "")
	require.Equal(t, 200, got.status)
	require.NotContains(t, string(got.body), ".muninn")
	require.Len(t, got.json(t)["commits"], int(end.Head))
	told := map[string]bool{}
	for _, c := range got.json(t)["commits"].([]any) {
		for _, ch := range c.(map[string]any)["changes"].([]any) {
			told[ch.(map[string]any)["file"].(string)] = true
		}
	}
	require.Equal(t, map[string]bool{note: true}, told)
	for id := range known {
		require.NotContains(t, string(got.body), id)
	}
}
