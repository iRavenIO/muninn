package store

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// shownRef is one reference as a route tells it.
type shownRef struct {
	How     string `json:"how"`
	File    *file  `json:"file"`
	From    *file  `json:"from"`
	Space   string `json:"space"`
	Name    string `json:"name"`
	Heading string `json:"heading"`
	Broken  bool   `json:"broken"`
	Hidden  bool   `json:"hidden"`
}

type refPage struct {
	Refs      []shownRef `json:"refs"`
	Unread    []string   `json:"unread"`
	NextAfter *string    `json:"next_after"`
}

func page(t *testing.T, a answer) refPage {
	t.Helper()
	require.Equal(t, 200, a.status, "%s", a.body)
	var p refPage
	require.NoError(t, json.Unmarshal(a.body, &p))
	return p
}

// refs asks the route of references of the caller's own space: rest is "<id>/out", "<id>/in" or "open".
func (w *world) refs(rest string) refPage {
	w.t.Helper()
	return page(w.t, w.get(root+"/me/refs/"+rest))
}

func pathOf(f *file) string {
	if f == nil {
		return ""
	}
	return f.Path
}

// targets are the paths that the references of a file point at; "?" and the name for an open one.
func (w *world) targets(id string) []string {
	w.t.Helper()
	out := []string{}
	for _, r := range w.refs(id + "/out").Refs {
		if r.File == nil {
			out = append(out, "?"+r.Name)
		} else {
			out = append(out, r.File.Path)
		}
	}
	return out
}

func (w *world) sources(id string) []string {
	w.t.Helper()
	out := []string{}
	for _, r := range w.refs(id + "/in").Refs {
		out = append(out, r.File.Path)
	}
	return out
}

func (w *world) openNames() []string {
	w.t.Helper()
	out := []string{}
	for _, r := range w.refs("open").Refs {
		out = append(out, r.From.Path+" "+r.Name)
	}
	return out
}

type vaultRef struct {
	How     string  `json:"how"`
	To      *string `json:"to"`
	Name    string  `json:"name"`
	Heading string  `json:"heading"`
}

func TestVault_LinksAndBacklinks(t *testing.T) {
	const dir = "../../testdata/vault"
	var want struct {
		Paths map[string]string     `json:"paths"`
		Out   map[string][]vaultRef `json:"out"`
		In    map[string][]string   `json:"in"`
		Open  []struct{ From, Name string }
		Tags  map[string][]string `json:"tags"`
	}
	raw, err := os.ReadFile(dir + "/expected.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &want))
	bodies := map[string]string{}
	require.NoError(t, fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == "expected.json" {
			return err
		}
		b, err := os.ReadFile(filepath.Join(dir, p))
		at := filepath.ToSlash(p)
		if as, ok := want.Paths[at]; ok {
			at = as
		}
		bodies[at] = string(b)
		return err
	}))
	// A file system may give a name back in another form of its accents than it was written in.
	require.Len(t, bodies, len(want.Out))

	order := slicesSortedKeys(bodies)
	for _, reversed := range []bool{false, true} {
		if reversed {
			slices.Reverse(order)
		}
		w := newWorld(t)
		var list []map[string]any
		var parts []part
		for i, p := range order {
			name := "p" + strconv.Itoa(i)
			list = append(list, map[string]any{"op": "put", "path": p, "base": 0, "part": name, "size": len(bodies[p])})
			parts = append(parts, part{name, bodies[p]})
		}
		b, err := json.Marshal(list)
		require.NoError(t, err)
		got := w.commit(string(b), parts)
		require.Equal(t, 200, got.status, "%s", got.body)
		id, tags := map[string]string{}, map[string][]string{}
		for _, f := range got.json(t)["files"].([]any) {
			m := f.(map[string]any)
			id[m["path"].(string)] = m["id"].(string)
			for _, v := range m["tags"].([]any) {
				tags[m["path"].(string)] = append(tags[m["path"].(string)], v.(string))
			}
		}
		require.Equal(t, want.Tags, tags)
		for p, refs := range want.Out {
			got := []vaultRef{}
			for _, r := range w.refs(id[p] + "/out").Refs {
				v := vaultRef{How: r.How, Name: r.Name, Heading: r.Heading}
				if r.File != nil {
					v.To = &r.File.Path
				}
				require.False(t, r.Broken || r.Hidden)
				got = append(got, v)
			}
			require.Equal(t, refs, got, "out of %s", p)
		}
		for p := range bodies {
			require.Equal(t, append([]string{}, want.In[p]...), slices.Compact(w.sources(id[p])), "in of %s", p)
		}
		var open []string
		for _, o := range want.Open {
			open = append(open, o.From+" "+o.Name)
		}
		require.Equal(t, open, w.openNames())
	}
}

func slicesSortedKeys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestOpenRef_BoundWhenFileAppears(t *testing.T) {
	w := newWorld(t)
	n := w.file("n.md", 0, "[[later]] and ![[pics/cat.png]]")
	require.Equal(t, []string{"?later", "?pics/cat.png"}, w.targets(n))
	require.Equal(t, []string{"n.md later", "n.md pics/cat.png"}, w.openNames())
	later := w.file("deep/later.md", 0, "here")
	w.file("x/pics/cat.png", 0, "png")
	require.Equal(t, []string{"deep/later.md", "x/pics/cat.png"}, w.targets(n))
	require.Equal(t, []string{"n.md"}, w.sources(later))
	require.Empty(t, w.openNames())
	// A file that fits better and comes afterwards does not take a bound link away.
	w.file("later.md", 0, "nearer")
	require.Equal(t, "deep/later.md", w.targets(n)[0])
	// A new version is read anew, against what is there now; one without the link has none.
	w.file("n.md", 1, "[[later]]")
	require.Equal(t, []string{"later.md"}, w.targets(n))
	require.Empty(t, w.sources(later))
}

func TestMove_KeepsReferences(t *testing.T) {
	w := newWorld(t)
	target := w.file("a/target.md", 0, "t")
	n := w.file("n.md", 0, "[[a/target]]")
	require.Equal(t, 200, w.post(byID(target)+"/move", `{"path":"b/renamed.md","base":1}`).status)
	require.Equal(t, []string{"b/renamed.md"}, w.targets(n))
	require.Equal(t, 200, w.post(byID(n)+"/move", `{"path":"c/n.md","base":1}`).status)
	require.Equal(t, []string{"c/n.md"}, w.sources(target))
}

func TestDeletedTarget_Broken(t *testing.T) {
	w := newWorld(t)
	target := w.file("t.md", 0, "t")
	n := w.file("n.md", 0, "[[t]]")
	one := func() shownRef { return w.refs(n + "/out").Refs[0] }
	require.False(t, one().Broken)
	require.Equal(t, 200, w.do(w.token, "DELETE", byID(target), nil, "odin-base", "1").status)
	require.True(t, one().Broken)
	require.Equal(t, "t.md", pathOf(one().File), "it is in the trash and can be brought back")
	require.Equal(t, []string{"n.md"}, w.sources(target))
	require.Equal(t, 200, w.post(byID(target)+"/restore", `{"base":1}`).status)
	require.False(t, one().Broken)
	require.Equal(t, 200, w.do(w.token, "DELETE", byID(target)+"?purge=true", nil, "odin-base", "1").status)
	require.True(t, one().Broken)
	require.Nil(t, one().File)
	require.Equal(t, 404, w.get(root+"/me/refs/"+target+"/in").status)
	require.Empty(t, w.openNames(), "a broken reference is not an open one")
	// Another file under the old name does not take the reference over.
	w.file("t.md", 0, "new")
	require.True(t, one().Broken)
}

// shared makes a shared space that every user reads and writes (or only those of the group grp_a).
func (w *world) sharedSpace(name string, everyone bool) string {
	w.t.Helper()
	id := ids.New("spc")
	w.shared.m[id] = domain.SharedSpace{ID: id, Name: name, Everyone: everyone, Read: []string{"grp_a"}, Write: []string{"grp_a"}}
	sid, err := space.NewID(w.tenant, id)
	require.NoError(w.t, err)
	_, err = w.gate.Creator.Create(w.t.Context(), sid)
	require.NoError(w.t, err)
	return id
}

func TestStatedRefs_OfTheHeaderAndOfCommits(t *testing.T) {
	w := newWorld(t)
	a, b := w.file("a.bin", 0, "a"), w.file("b.bin", 0, "b")
	got := w.put("c.bin", 0, "c", "odin-refs", a+", "+b+","+a+",odin-file://"+w.user+"/"+a)
	require.Equal(t, 201, got.status, "%s", got.body)
	c := got.json(t)["file"].(map[string]any)["id"].(string)
	out := w.refs(c + "/out").Refs
	require.Len(t, out, 2, "each target once, also when it is named as of this space")
	require.Equal(t, "stated", out[0].How)
	require.Equal(t, []string{"a.bin", "b.bin"}, w.targets(c))
	require.Equal(t, []string{"c.bin"}, w.sources(a))

	note := w.commit(`[{"op":"put","path":"n.md","base":0,"part":"p","size":5,"refs":["`+b+`"]}]`, []part{{"p", "[[a.bin]]"}})
	require.Equal(t, 400, note.status, "a part longer than it is said")
	note = w.commit(`[{"op":"put","path":"n.md","base":0,"part":"p","size":9,"refs":["`+b+`"]}]`, []part{{"p", "[[a.bin]]"}})
	require.Equal(t, 200, note.status, "%s", note.body)
	n := note.json(t)["files"].([]any)[0].(map[string]any)["id"].(string)
	require.Equal(t, []string{"a.bin", "b.bin"}, w.targets(n))

	// A new version has the references it states and no others.
	require.Equal(t, 200, w.put("c.bin", 1, "c2").status)
	require.Empty(t, w.targets(c))

	before := w.versions()
	shared := w.sharedSpace("s", true)
	many := strings.Repeat(","+a, 1001)[1:]
	for name, refs := range map[string]string{
		"a file that is not there": ids.New("fil"), "no id": "x", "a path": "a.bin", "an empty entry": a + ",",
		"a version of a file of this space": "odin-file://" + w.user + "/" + a + "@1",
		"a space that is not there":         "odin-file://" + ids.New("spc") + "/" + a,
		"a file that is not in that space":  "odin-file://" + shared + "/" + a,
		"another user's space":              "odin-file://" + ids.New("usr") + "/" + a,
		"too many":                          many,
	} {
		got := w.put("d.bin", 0, "d", "odin-refs", refs)
		require.Equal(t, 400, got.status, "%s: %s", name, got.body)
		require.Equal(t, "invalid_request", got.code(t), name)
	}
	require.Equal(t, 400, w.commit(`[{"op":"put","path":"d.bin","base":0,"part":"p","size":1,"refs":"x"}]`, []part{{"p", "d"}}).status)
	require.Equal(t, 400, w.commit(`[{"op":"delete","file":"`+a+`","base":1,"refs":["`+b+`"]}]`, nil).status)
	require.Len(t, w.versions(), len(before), "nothing of a refused write is kept")
}

// A reader who may not see the space a reference goes into learns that there is one and nothing else, whether the
// target is there or not.
func TestCrossSpaceRef_HiddenFromReaderWithoutRight(t *testing.T) {
	var logs bytes.Buffer
	logx.Setup(&logs, "store", true)
	defer logx.Setup(io.Discard, "", false)
	w := newWorld(t)
	open, closed := w.sharedSpace("open", true), w.sharedSpace("closed", false)
	// The writer is in the group of the closed space.
	w.issuer.User(t, w.user, map[string]any{"groups": []string{"grp_a"}})
	w.token = w.issuer.Token(t, map[string]any{"sub": w.user, "groups": []string{"grp_a"}})
	put := func(space, path, body string, headers ...string) string {
		got := w.do(w.token, "PUT", root+"/"+space+"/files/path:"+path, strings.NewReader(body),
			append([]string{"odin-base", "0"}, headers...)...)
		require.Equal(t, 201, got.status, "%s", got.body)
		return got.json(t)["file"].(map[string]any)["id"].(string)
	}
	secret := put(closed, "secret-name.md", "hidden")
	gone := put(closed, "gone-name.md", "hidden")
	from := put(open, "from.bin", "x", "odin-refs", "odin-file://"+closed+"/"+secret+"@1,odin-file://"+closed+"/"+gone)
	out := root + "/" + open + "/refs/" + from + "/out"

	writer := page(t, w.get(out)).Refs
	require.Equal(t, "secret-name.md", pathOf(writer[0].File))
	require.Equal(t, closed, writer[0].Space)

	outsider := ids.New("usr")
	w.issuer.User(t, outsider, nil)
	token := w.issuer.Token(t, map[string]any{"sub": outsider})
	logs.Reset()
	there := w.do(token, "GET", out, nil)
	thereLog := logs.String()
	require.NotContains(t, string(there.body), "secret")
	require.NotContains(t, string(there.body), closed)
	require.NotContains(t, string(there.body), secret)
	for _, r := range page(t, there).Refs {
		require.Equal(t, shownRef{How: "stated", Hidden: true}, r)
	}

	require.Equal(t, 200, w.do(w.token, "DELETE", root+"/"+closed+"/files/"+gone+"?purge=true", nil, "odin-base", "1").status)
	logs.Reset()
	after := w.do(token, "GET", out, nil)
	require.Equal(t, string(there.body), string(after.body))
	require.Equal(t, strip(t, thereLog), strip(t, logs.String()))
	require.True(t, page(t, w.get(out)).Refs[1].Broken, "who may see it is told that it is gone")
}

// strip leaves of the log's lines what two equal requests share.
func strip(t *testing.T, log string) []string {
	t.Helper()
	var out []string
	for l := range strings.Lines(log) {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &m))
		for _, k := range []string{"time", "request_id", "duration_ms"} {
			delete(m, k)
		}
		b, err := json.Marshal(m)
		require.NoError(t, err)
		out = append(out, string(b))
	}
	return out
}

func TestRefs_MemberLookIsRecorded(t *testing.T) {
	w := newWorld(t)
	// The writer is in the group that writes it.
	w.issuer.User(t, w.user, map[string]any{"groups": []string{"grp_a"}})
	w.token = w.issuer.Token(t, map[string]any{"sub": w.user, "groups": []string{"grp_a"}})
	target := w.file("t.md", 0, "t")
	n := w.file("n.md", 0, "[[t]] [[nothing]]")
	_, owner := w.member("owner")
	_, developer := w.member("developer")
	records := func() []string { return w.mem.under("/access/") }
	of := root + "/" + w.user + "/refs/"
	require.Equal(t, 403, w.do(developer, "GET", of+n+"/out", nil).status)
	require.Empty(t, records())
	got := page(t, w.do(owner, "GET", of+n+"/out", nil))
	require.Equal(t, "t.md", pathOf(got.Refs[0].File))
	require.Len(t, records(), 2, "the file, and the listing its neighbours are in")
	require.Equal(t, "n.md", pathOf(page(t, w.do(owner, "GET", of+target+"/in", nil)).Refs[0].File))
	require.Len(t, records(), 4)
	require.Len(t, page(t, w.do(owner, "GET", of+"open", nil)).Refs, 1)
	require.Len(t, records(), 5)

	// A member's look into a shared space at a reference into a user's space opens that space, and is recorded there.
	shared := w.sharedSpace("s", true)
	got2 := w.do(w.token, "PUT", root+"/"+shared+"/files/path:f.bin", strings.NewReader("x"), "odin-base", "0",
		"odin-refs", "odin-file://"+w.user+"/"+target)
	require.Equal(t, 201, got2.status, "%s", got2.body)
	from := got2.json(t)["file"].(map[string]any)["id"].(string)
	count := len(records())
	refs := page(t, w.do(owner, "GET", root+"/"+shared+"/refs/"+from+"/out", nil)).Refs
	require.Equal(t, "t.md", pathOf(refs[0].File))
	require.Len(t, records(), count+1)
	refs = page(t, w.do(developer, "GET", root+"/"+shared+"/refs/"+from+"/out", nil)).Refs
	require.Equal(t, shownRef{How: "stated", Hidden: true}, refs[0])
	require.Len(t, records(), count+1)
	// Never: nothing of a user's content.
	w.mode = "never"
	refs = page(t, w.do(owner, "GET", root+"/"+shared+"/refs/"+from+"/out", nil)).Refs
	require.Equal(t, shownRef{How: "stated", Hidden: true}, refs[0])
	require.Equal(t, 403, w.do(owner, "GET", of+"open", nil).status)
}

func TestRefs_PagesAndUnknownFiles(t *testing.T) {
	w := newWorld(t)
	target := w.file("t.md", 0, "t")
	for i := range 5 {
		w.file("n"+strconv.Itoa(i)+".md", 0, "[[t]] [[t#h]] [[open"+strconv.Itoa(i)+"]]")
	}
	for _, route := range []string{target + "/in", "open"} {
		var seen []string
		after := ""
		for {
			p := page(t, w.get(root+"/me/refs/"+route+"?limit=2&after="+url.QueryEscape(after)))
			for _, r := range p.Refs {
				from := pathOf(r.From)
				if from == "" {
					from = pathOf(r.File)
				}
				seen = append(seen, from)
			}
			if p.NextAfter == nil {
				break
			}
			after = *p.NextAfter
		}
		want := []string{"n0.md", "n1.md", "n2.md", "n3.md", "n4.md"}
		require.Equal(t, want, slices.Compact(seen), route)
	}
	require.Equal(t, 404, w.get(root+"/me/refs/"+ids.New("fil")+"/out").status)
	require.Equal(t, 404, w.get(root+"/me/refs/x/out").status)
	require.Equal(t, 400, w.get(root+"/me/refs/open?after=!").status)
	require.Equal(t, 200, w.get(root+"/me/refs/path:t.md/in").status)
}

func TestNote_PastABound_StoredAndTold(t *testing.T) {
	w := newWorld(t)
	w.limits.FileBytes = 8 << 20
	body := "[[x]] #tag " + strings.Repeat("y", 4<<20)
	big := w.file("big.md", 0, body)
	got := w.refs(big + "/out")
	require.Empty(t, got.Refs)
	require.Equal(t, []string{"body"}, got.Unread)
	require.Equal(t, body, string(w.get(byID(big)).body))
	front := w.file("front.md", 0, "---\nk: *a\n---\n[[x]]")
	got = w.refs(front + "/out")
	require.Equal(t, []string{"front"}, got.Unread)
	require.Len(t, got.Refs, 1)
}

func TestNote_NothingOfItsTextInLogsOrEvents(t *testing.T) {
	var logs bytes.Buffer
	logx.Setup(&logs, "store", true)
	defer logx.Setup(io.Discard, "", false)
	w := newWorld(t)
	n := w.file("quiet-path.md", 0, "---\nquiet-key: quiet-value\n---\n[[quiet-link#quiet-heading]] #quiet-tag")
	bad := w.put("quiet-other.bin", 0, "x", "odin-refs", "quiet-ref")
	require.Equal(t, 400, bad.status)
	w.refs(n + "/out")
	w.refs("open")
	events, err := json.Marshal(w.gate.Queue.(*testkit.FakeQueue).Sent("odin.muninn.space.changed"))
	require.NoError(t, err)
	for _, secret := range []string{"quiet-path", "quiet-key", "quiet-value", "quiet-link", "quiet-heading", "quiet-tag", "quiet-ref"} {
		require.NotContains(t, logs.String(), secret)
		require.NotContains(t, string(events), secret)
		require.NotContains(t, string(bad.body), secret)
	}
}

func TestRestore_TheAnswersAreOfTheRestoredText(t *testing.T) {
	w := newWorld(t)
	a := w.file("a.md", 0, "")
	n := w.file("n.md", 0, "[[a]] #old")
	w.file("n.md", 1, "[[b]] #new")
	require.Empty(t, w.sources(a))
	got := w.post(byID(n)+"/restore", `{"base":2,"version":1}`)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, []any{"old"}, got.json(t)["file"].(map[string]any)["tags"])
	require.Equal(t, []string{"a.md"}, w.targets(n))
	require.Equal(t, []string{"n.md"}, w.sources(a))
	require.Empty(t, w.openNames())
	// The feed tells the restored version's tags, also after a later one has others.
	w.file("n.md", 3, "#later")
	feed := w.get(root + "/me/changes?after=3")
	require.Equal(t, 200, feed.status, "%s", feed.body)
	first := feed.json(t)["commits"].([]any)[0].(map[string]any)["changes"].([]any)[0].(map[string]any)
	require.Equal(t, "restore", first["op"])
	require.Equal(t, []any{"old"}, first["tags"])
}

// muninn commits to a space as Muninn itself, and gives the ids of the files in the order of the changes.
func (w *world) muninn(spaceID string, changes ...space.Change) []string {
	w.t.Helper()
	sid, err := space.NewID(w.tenant, spaceID)
	require.NoError(w.t, err)
	h, err := w.gate.Creator.Create(w.t.Context(), sid)
	require.NoError(w.t, err)
	sp := w.gate.Spaces.Space(sid, h)
	_, _, err = sp.Commit(w.t.Context(), space.Muninn, changes)
	require.NoError(w.t, err)
	st, err := sp.State(w.t.Context())
	require.NoError(w.t, err)
	var out []string
	for _, c := range changes {
		if f := st.At(c.Path); f != nil {
			out = append(out, f.ID)
		}
	}
	return out
}

func own(path string, stated ...domain.Ref) space.Change {
	return space.Change{Op: domain.OpPut, Path: path, Body: strings.NewReader("x"), Size: 1, StatedRefs: stated}
}

// A link to a file of Muninn's own answers like a link to a name that does not exist, and Muninn's files are
// neither source nor target in the lists.
func TestRefs_MuninnsOwnFilesAreNotShown(t *testing.T) {
	w := newWorld(t)
	seen := w.file("seen.md", 0, "s")
	// Written before the index is there, and after: neither is ever bound to it.
	early := w.file("early.md", 0, "[[.muninn/search.db]] [[seen]]")
	ids := w.muninn(w.user, own(domain.SearchFile))
	index := ids[0]
	late := w.file("late.md", 0, "![[.MUNINN/Search.db#h]] [[search.db]] [[.muninn/nothing]]")

	check := func(when string) {
		t.Helper()
		require.Equal(t, shownRef{How: "link", Name: ".muninn/search.db"}, w.refs(early + "/out").Refs[0], when)
		require.Equal(t, "seen.md", pathOf(w.refs(early + "/out").Refs[1].File), "other links resolve as before")
		got := w.refs(late + "/out").Refs
		require.Equal(t, []shownRef{{How: "embed", Name: ".MUNINN/Search.db", Heading: "h"}}, got[:1], when)
		require.Equal(t, shownRef{How: "link", Name: ".muninn/nothing"}, got[2], when)
		require.ElementsMatch(t, []string{"early.md .muninn/search.db", "late.md .MUNINN/Search.db", "late.md search.db",
			"late.md .muninn/nothing"}, w.openNames(), when)
		require.Equal(t, []string{"early.md"}, w.sources(seen), when)
	}
	check("the index is there")
	require.Equal(t, shownRef{How: "link", Name: "search.db"}, w.refs(late + "/out").Refs[1])
	require.Equal(t, 404, w.get(root+"/me/refs/"+index+"/in").status)
	require.Equal(t, 404, w.get(root+"/me/refs/path:.muninn/search.db/out").status)

	// A file of this space cannot be linked by its id: a commit that states it is refused, like one that states a
	// file that is not there.
	require.Equal(t, 400, w.put("stated.bin", 0, "c", "odin-refs", index).status)
	for _, route := range []string{early + "/out", late + "/out", "open"} {
		require.NotContains(t, string(w.get(root+"/me/refs/"+route).body), index, route)
	}

	// A file of Muninn's own as the source.
	w.muninn(w.user, own(".muninn/report.md", domain.Ref{How: domain.RefStated, To: seen}))
	w.muninn(w.user, space.Change{Op: domain.OpPut, Path: ".muninn/note.md", Kind: domain.KindNote,
		Body: strings.NewReader("[[seen]] [[wanted]]"), Size: 19})
	check("with files of its own that link")

	// The index is built anew: the old file is gone for good.
	w.muninn(w.user, space.Change{Op: domain.OpPurge, FileID: index, Base: 1}, own(domain.SearchFile))
	require.Equal(t, shownRef{How: "link", Name: ".muninn/search.db"}, w.refs(early + "/out").Refs[0])
	require.Equal(t, shownRef{How: "embed", Name: ".MUNINN/Search.db", Heading: "h"}, w.refs(late + "/out").Refs[0])
	require.Contains(t, w.openNames(), "early.md .muninn/search.db")
}

// The same from another space: not even the space is told.
func TestCrossSpaceRef_MuninnsOwnFile(t *testing.T) {
	w := newWorld(t)
	shared := w.sharedSpace("s", true)
	index := w.muninn(w.user, own(domain.SearchFile))[0]
	from := w.muninn(shared, own("from.bin", domain.Ref{How: domain.RefStated, To: "odin-file://" + w.user + "/" + index},
		domain.Ref{How: domain.RefStated, To: "odin-file://" + w.user + "/" + index + "@9"}))[0]
	w.issuer.User(t, w.user, map[string]any{"groups": []string{"grp_a"}})
	w.token = w.issuer.Token(t, map[string]any{"sub": w.user, "groups": []string{"grp_a"}})
	got := w.get(root + "/" + shared + "/refs/" + from + "/out")
	require.Equal(t, []shownRef{{How: "stated"}, {How: "stated"}}, page(t, got).Refs)
	require.NotContains(t, string(got.body), index)
	require.NotContains(t, string(got.body), w.user)

	// Stating one is refused, like stating a file that is not there.
	refused := w.put("d.bin", 0, "d", "odin-refs", "odin-file://"+shared+"/"+w.muninn(shared, own(domain.SearchFile))[0])
	require.Equal(t, 400, refused.status, "%s", refused.body)
}

// A written link never means a file of Muninn's own: the user's file of that name is found, and the other names stay
// open, before the index is there, while it is, when it is built anew and when it is gone.
func TestRefs_LinksNeverBindToMuninnsOwn(t *testing.T) {
	w := newWorld(t)
	mine := w.file("notes/search.md", 0, "s")
	early := w.file("other/early.md", 0, "[[search]] [[search.db]] [[.muninn/search.db]]")
	late, index := "", ""
	check := func(when string) {
		t.Helper()
		sources := []string{"other/early.md"}
		for _, id := range []string{early, late} {
			if id == "" {
				continue
			}
			got := w.refs(id + "/out").Refs
			require.Equal(t, "notes/search.md", pathOf(got[0].File), when)
			require.Equal(t, []shownRef{{How: "link", Name: "search.db"}, {How: "link", Name: ".muninn/search.db"}}, got[1:], when)
		}
		open := []string{"other/early.md search.db", "other/early.md .muninn/search.db"}
		if late != "" {
			sources = append(sources, "other/late.md")
			open = append(open, "other/late.md search.db", "other/late.md .muninn/search.db")
		}
		require.ElementsMatch(t, open, w.openNames(), when)
		require.ElementsMatch(t, sources, w.sources(mine), when)
	}
	check("before the index")
	index = w.muninn(w.user, own(domain.SearchFile))[0]
	late = w.file("other/late.md", 0, "[[search]] [[search.db]] [[.muninn/search.db]]")
	check("the index is there")
	index = w.muninn(w.user, space.Change{Op: domain.OpPurge, FileID: index, Base: 1}, own(domain.SearchFile))[0]
	check("the index is built anew")
	w.muninn(w.user, space.Change{Op: domain.OpPurge, FileID: index, Base: 1})
	check("the index is gone")

	// The user's own file of the very name, which comes while the index is there.
	w.muninn(w.user, own(domain.SearchFile))
	theirs := w.file("data/search.db", 0, "d")
	require.Equal(t, []string{"notes/search.md", "data/search.db", "?.muninn/search.db"}, w.targets(early))
	require.ElementsMatch(t, []string{"other/early.md", "other/late.md"}, w.sources(theirs))
}

// A space may hold a reference that was bound to such a file before: it is told as open.
func TestRefs_BoundToMuninnsOwnBefore(t *testing.T) {
	st := domain.NewState()
	index, note := ids.New("fil"), ids.New("fil")
	version := []domain.Version{{N: 1}}
	ref := domain.Ref{How: domain.RefLink, To: index, Name: "search"}
	require.NoError(t, st.Add(&domain.File{ID: index, Path: domain.SearchFile, Versions: version}))
	require.NoError(t, st.Add(&domain.File{ID: note, Path: "n.md", Versions: version, Refs: []domain.Ref{ref}}))
	require.True(t, ofMuninn(st, ref))
	require.True(t, dangling(st, ref))
	require.Equal(t, []string{note}, openFiles(st))
}

// Such a reference that was bound by a bare name to an index which was built anew since is told as open too, not as
// broken: the file is gone, and only the name is left to tell by.
func TestRefs_BoundByBareNameToAGoneIndex(t *testing.T) {
	st := domain.NewState()
	note := ids.New("fil")
	refs := []domain.Ref{{How: domain.RefLink, To: ids.New("fil"), Name: "search"},
		{How: domain.RefLink, To: ids.New("fil"), Name: "Search.DB"}}
	require.NoError(t, st.Add(&domain.File{ID: note, Path: "n.md", Versions: []domain.Version{{N: 1}}, Refs: refs}))
	for _, ref := range refs {
		require.True(t, dangling(st, ref), ref.Name)
	}
	require.Equal(t, []string{note}, openFiles(st))
	require.False(t, dangling(st, domain.Ref{How: domain.RefLink, To: ids.New("fil"), Name: "other"}), "broken, not open")
}
