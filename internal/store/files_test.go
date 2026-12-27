package store

import (
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

func TestSpaces_ListAndNumbers(t *testing.T) {
	w := newWorld(t)
	open, closed := ids.New("spc"), ids.New("spc")
	w.shared.m[open] = domain.SharedSpace{ID: open, Name: "open", Everyone: true}
	w.shared.m[closed] = domain.SharedSpace{ID: closed, Name: "closed", Read: []string{"grp_a"}}
	got := w.get(root)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.JSONEq(t, `{"spaces":[{"user":"`+w.user+`","kind":"user","name":"me","read":true,"write":true},
		{"id":"`+open+`","kind":"shared","name":"open","read":true,"write":false}]}`, string(got.body))
	require.Empty(t, w.mem.objects, "a listing makes no space")
	// A key without a user sees only what its scopes give.
	got = w.do(w.issuer.Key(t, "muninn.shared.read"), "GET", root, nil)
	require.Contains(t, string(got.body), closed)
	require.NotContains(t, string(got.body), `"user"`)

	got = w.get(root + "/me")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.JSONEq(t, `{"kind":"user","files":0,"bytes":0,"limit_bytes":1073741824,"head":0,"changed_at":null,
		"template":{"id":"","version":0}}`, string(got.body))
	w.file("a.md", 0, "hello")
	_, member := w.member("reader")
	got = w.do(member, "GET", root+"/"+w.user, nil)
	require.JSONEq(t, `{"kind":"user","files":1,"bytes":5,"limit_bytes":1073741824,"head":1,
		"changed_at":"2026-03-01T12:00:00.000Z","template":{"id":"","version":0}}`, string(got.body))
	require.Empty(t, w.mem.under("/access/"), "numbers are not recorded")
}

func TestPut_AndGet(t *testing.T) {
	w := newWorld(t)
	got := w.put("notes/a.md", 0, "# hello", "Content-Type", "text/markdown; charset=utf-8")
	require.Equal(t, 201, got.status, "%s", got.body)
	f := got.json(t)["file"].(map[string]any)
	id := f["id"].(string)
	require.Equal(t, map[string]any{"id": id, "path": "notes/a.md", "kind": "note", "media_type": "text/markdown",
		"version": 1.0, "size": 7.0, "sha256": f["sha256"], "changed_at": "2026-03-01T12:00:00.000Z", "changed_by": "user",
		"deleted_at": nil, "tags": []any{}}, f)
	require.Equal(t, 1.0, got.json(t)["commit"])
	for _, address := range []string{byID(id), at("notes/a.md")} {
		got = w.get(address)
		require.Equal(t, 200, got.status)
		require.Equal(t, "# hello", string(got.body))
		h := got.header
		require.Equal(t, "1", h.Get("odin-version"))
		require.Equal(t, id, h.Get("odin-file-id"))
		require.Equal(t, `"`+f["sha256"].(string)+`"`, h.Get("ETag"))
		require.Equal(t, "7", h.Get("Content-Length"))
		require.Equal(t, "text/markdown; charset=utf-8", h.Get("Content-Type"))
		require.Equal(t, `attachment; filename=a.md`, h.Get("Content-Disposition"))
		require.Equal(t, "nosniff", h.Get("X-Content-Type-Options"))
		require.Equal(t, "default-src 'none'; sandbox", h.Get("Content-Security-Policy"))
		require.Equal(t, "private, no-store", h.Get("Cache-Control"))
		require.Equal(t, "bytes", h.Get("Accept-Ranges"))
	}
	head := w.do(w.token, "HEAD", byID(id), nil)
	require.Equal(t, 200, head.status)
	require.Equal(t, "7", head.header.Get("Content-Length"))
	require.Empty(t, head.body)
	got = w.put("notes/a.md", 1, "# again")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, 2.0, got.json(t)["file"].(map[string]any)["version"])
	// A path is what was written, and a file is found by it only as it was written.
	require.Equal(t, "file_not_found", w.get(at("Notes/A.md")).code(t))
	require.Equal(t, "file_not_found", w.get(at("nothing")).code(t))
	require.Equal(t, "file_not_found", w.get(byID(ids.New("fil"))).code(t))
	require.Equal(t, "file_not_found", w.get(byID("nonsense")).code(t))
}

// What a browser is given cannot run as a page of the platform, whatever was claimed for it.
func TestGet_NeverAPageOfThePlatform(t *testing.T) {
	w := newWorld(t)
	for i, claimed := range []string{"text/html", "application/javascript", "text/javascript", "image/svg+xml",
		"application/xhtml+xml", "text/xml", "text/css", "application/wasm", "multipart/x-mixed-replace"} {
		name := "f" + string(rune('a'+i)) + ".html"
		require.Equal(t, 201, w.put(name, 0, "<script>1</script>", "Content-Type", claimed).status, claimed)
		got := w.get(at(name))
		require.Equal(t, "application/octet-stream", got.header.Get("Content-Type"), claimed)
		require.Equal(t, "nosniff", got.header.Get("X-Content-Type-Options"))
		require.True(t, strings.HasPrefix(got.header.Get("Content-Disposition"), "attachment"))
	}
	require.Equal(t, "invalid_request", w.put("x", 0, "1", "Content-Type", "not a type;;").code(t))
	for _, name := range []string{`a"; filename="b.exe`, "a;b.txt", "é ü.txt", `back\slash`, "100%.txt"} {
		require.Equal(t, 201, w.put(name, 0, "1").status, name)
		got := w.get(at(name))
		require.Equal(t, 200, got.status, name)
		_, params, err := parseDisposition(got.header.Get("Content-Disposition"))
		require.NoError(t, err, name)
		require.Equal(t, map[string]string{"filename": name}, params)
	}
}

func TestPut_WrongBase_409(t *testing.T) {
	w := newWorld(t)
	id := w.file("a", 0, "one")
	w.file("a", 1, "two")
	before := w.versions()
	for name, c := range map[string]struct {
		path    string
		base    int
		present any
	}{"old": {"a", 1, 2.0}, "ahead": {"a", 3, 2.0}, "as new": {"a", 0, 1.0}, "not there": {"b", 1, 0.0}} {
		got := w.put(c.path, c.base, "three")
		require.Equal(t, 409, got.status, "%s %s", name, got.body)
		require.Equal(t, "version_conflict", got.code(t), name)
		if name == "not there" || name == "old" || name == "ahead" {
			require.Equal(t, c.present, got.detail(t, "version"), name)
		}
	}
	require.Equal(t, before, w.versions(), "nothing of a refused body is kept")
	for _, address := range []string{byID(id) + "/move", byID(id) + "/restore"} {
		body := `{"path":"c","base":1}`
		if strings.HasSuffix(address, "restore") {
			body = `{"base":1,"version":1}`
		}
		require.Equal(t, "version_conflict", w.post(address, body).code(t), address)
		require.Equal(t, "invalid_request", w.post(address, strings.Replace(body, `"base":1`, `"other":1`, 1)).code(t), address)
	}
	for _, q := range []string{"", "?purge=true"} {
		require.Equal(t, "version_conflict", w.do(w.token, "DELETE", byID(id)+q, nil, "odin-base", "1").code(t))
		require.Equal(t, "invalid_request", w.do(w.token, "DELETE", byID(id)+q, nil).code(t))
	}
	for _, bad := range []string{"", "-1", "one", "1.5"} {
		got := w.do(w.token, "PUT", at("a"), strings.NewReader("x"), "odin-base", bad)
		require.Equal(t, "invalid_request", got.code(t), bad)
	}
	require.Equal(t, "2", w.get(at("a")).header.Get("odin-version"))
}

func TestPut_Refused(t *testing.T) {
	w := newWorld(t)
	send := func(body io.Reader, headers ...string) answer {
		return w.do(w.token, "PUT", at("a"), body, append([]string{"odin-base", "0"}, headers...)...)
	}
	// The length is said before the body comes: without it nothing is read.
	got := send(io.MultiReader(strings.NewReader("x")))
	require.Equal(t, "invalid_request", got.code(t))
	require.Equal(t, "Content-Length", got.detail(t, "field"))
	require.Equal(t, "invalid_request", send(strings.NewReader("x"), "odin-kind", "page").code(t))
	// Stated references come with the notes; until then they are not silently dropped.
	require.Equal(t, "invalid_request", send(strings.NewReader("x"), "odin-refs", ids.New("fil")).code(t))
	require.Equal(t, "invalid_request", send(strings.NewReader("x"), "Idempotency-Key", strings.Repeat("k", 129)).code(t))
	require.Equal(t, "invalid_request", w.do(w.token, "PUT", byID(ids.New("fil")), strings.NewReader("x"), "odin-base", "0").code(t))
	require.Empty(t, w.versions())
	require.Equal(t, 201, send(strings.NewReader("")).status, "an empty file is a file")
	got = w.get(at("a"))
	require.Equal(t, 200, got.status)
	require.Equal(t, "0", got.header.Get("Content-Length"))
}

func TestPath_Routes(t *testing.T) {
	w := newWorld(t)
	w.file("a/B.md", 0, "x")
	before := w.versions()
	for path, reason := range map[string]string{
		"": "", strings.Repeat("a/", 600) + "a": "too_long", strings.Repeat("a", 256): "part_too_long",
		"../x": "dot_part", "a/./b": "dot_part", "a\nb": "control_character", ".muninn/x": "reserved",
		".MUNINN/x": "reserved", "a\xffb": "not_utf8", "A/b.md": "case_clash", "a//b": "empty", "a/": "empty",
		"/a": "empty", "c.vec/x": "inside_collection",
	} {
		got := w.put(path, 0, "y")
		if path == "" {
			require.Equal(t, 404, got.status)
			continue
		}
		require.Equal(t, "path_invalid", got.code(t), "%q %s", path, got.body)
		require.Equal(t, reason, got.detail(t, "reason"), "%q", path)
	}
	other := w.file("c", 0, "z")
	got := w.post(byID(other)+"/move", `{"path":"a/B.md","base":1}`)
	require.Equal(t, "taken", got.detail(t, "reason"), "%s", got.body)
	require.Len(t, w.versions(), len(before)+1)
}

func TestFiles_Listing(t *testing.T) {
	w := newWorld(t)
	for _, p := range []string{"b.md", "a/2.txt", "a/1.md", "c.bin"} {
		w.file(p, 0, "x")
	}
	gone := w.file("a/0.md", 0, "x")
	require.Equal(t, 200, w.do(w.token, "DELETE", byID(gone), nil, "odin-base", "1").status)
	list := root + "/me/files"
	require.Equal(t, []string{"a/1.md", "a/2.txt", "b.md", "c.bin"}, paths(t, w.get(list)))
	require.Equal(t, []string{"a/1.md", "a/2.txt"}, paths(t, w.get(list+"?prefix=a/")))
	require.Equal(t, []string{"a/1.md", "b.md"}, paths(t, w.get(list+"?kind=note")))
	trash := w.get(list + "?trash=1")
	require.Equal(t, []string{"a/0.md"}, paths(t, trash))
	require.Equal(t, "2026-03-01T12:00:00.000Z", trash.json(t)["files"].([]any)[0].(map[string]any)["deleted_at"])
	var all []string
	after, pages := "", 0
	for {
		got := w.get(list + "?limit=3&after=" + url.QueryEscape(after))
		all = append(all, paths(t, got)...)
		pages++
		next, _ := got.json(t)["next_after"].(string)
		if next == "" {
			require.Nil(t, got.json(t)["next_after"])
			break
		}
		after = next
	}
	require.Equal(t, []string{"a/1.md", "a/2.txt", "b.md", "c.bin"}, all)
	require.Equal(t, 2, pages)
	for _, bad := range []string{"?limit=201", "?limit=0", "?kind=page", "?after=%21", "?trash=yes"} {
		require.Equal(t, "invalid_request", w.get(list+bad).code(t), bad)
	}
}

func TestVersions(t *testing.T) {
	w := newWorld(t)
	id := w.file("a", 0, "one")
	w.clock.Add(1e9)
	w.file("a", 1, "three")
	got := w.get(byID(id) + "/versions")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.JSONEq(t, `{"versions":[{"version":1,"size":3,"at":"2026-03-01T12:00:00.000Z","author":"user","commit":1},
		{"version":2,"size":5,"at":"2026-03-01T12:00:01.000Z","author":"user","commit":2}]}`, string(got.body))
	require.Equal(t, string(got.body), string(w.get(at("a")+"/versions").body))
	require.Equal(t, "file_not_found", w.get(byID(ids.New("fil"))+"/versions").code(t))
}

func TestGet_OldVersion(t *testing.T) {
	w := newWorld(t)
	id := w.file("a", 0, "one")
	w.file("a", 1, "three")
	got := w.get(byID(id) + "?version=1")
	require.Equal(t, "one", string(got.body))
	require.Equal(t, "1", got.header.Get("odin-version"))
	require.Equal(t, "3", got.header.Get("Content-Length"))
	require.Equal(t, "file_not_found", w.get(byID(id)+"?version=3").code(t))
	for _, bad := range []string{"0", "-1", "x"} {
		require.Equal(t, "invalid_request", w.get(byID(id)+"?version="+bad).code(t), bad)
	}
}

func TestMove(t *testing.T) {
	w := newWorld(t)
	id := w.file("a", 0, "one")
	got := w.post(byID(id)+"/move", `{"path":"b/c","base":1}`)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, "b/c", got.json(t)["file"].(map[string]any)["path"])
	require.Equal(t, "one", string(w.get(at("b/c")).body))
	require.Equal(t, "file_not_found", w.get(at("a")).code(t))
	require.Equal(t, 200, w.post(at("b/c")+"/move", `{"path":"a","base":1}`).status)
}

func TestRestore_FromTrash_AndOldVersion(t *testing.T) {
	w := newWorld(t)
	id := w.file("a", 0, "one")
	w.file("a", 1, "two")
	got := w.do(w.token, "DELETE", at("a"), nil, "odin-base", "2")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, 3.0, got.json(t)["commit"])
	require.Equal(t, "file_not_found", w.get(at("a")).code(t))
	require.Equal(t, "two", string(w.get(byID(id)).body), "a file in the trash is still read by its id")
	got = w.post(byID(id)+"/restore", `{"base":2}`)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Nil(t, got.json(t)["file"].(map[string]any)["deleted_at"])
	require.Equal(t, "two", string(w.get(at("a")).body))
	objects := w.versions()
	got = w.post(byID(id)+"/restore", `{"base":2,"version":1}`)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, 3.0, got.json(t)["file"].(map[string]any)["version"])
	require.Equal(t, "one", string(w.get(at("a")).body))
	require.Equal(t, objects, w.versions(), "a restored version names the object it had")
	require.Equal(t, "invalid_request", w.post(byID(id)+"/restore", `{"base":3}`).code(t), "not in the trash")
	require.Equal(t, "file_not_found", w.post(byID(id)+"/restore", `{"base":3,"version":9}`).code(t))
	// Its path was taken meanwhile.
	require.Equal(t, 200, w.do(w.token, "DELETE", byID(id), nil, "odin-base", "3").status)
	w.file("a", 0, "new")
	require.Equal(t, 400, w.post(byID(id)+"/restore", `{"base":3}`).status)
}

func TestPurge(t *testing.T) {
	w := newWorld(t)
	id := w.file("a", 0, "one")
	w.file("a", 1, "two")
	other := w.file("b", 0, "stays")
	got := w.do(w.token, "DELETE", byID(id)+"?purge=true", nil, "odin-base", "2")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Empty(t, w.mem.under("/v/"+id+"/"), "every object of the file is gone before the answer")
	require.Len(t, w.mem.under("/v/"+other+"/"), 1)
	require.Equal(t, "file_not_found", w.get(byID(id)).code(t))
	require.Equal(t, "invalid_request", w.do(w.token, "DELETE", byID(other)+"?purge=yes", nil, "odin-base", "1").code(t))
}

func TestSpaceFull_413(t *testing.T) {
	w := newWorld(t)
	w.limits.SpaceBytes = 10
	id := w.file("a", 0, "123456")
	before := w.versions()
	for _, got := range []answer{w.put("b", 0, "12345"), w.put("a", 1, "12345"),
		w.commit(`[{"op":"put","path":"c","base":0,"part":"p","size":3},{"op":"put","path":"d","base":0,"part":"q","size":3}]`,
			[]part{{"p", "123"}, {"q", "123"}})} {
		require.Equal(t, 413, got.status, "%s", got.body)
		require.Equal(t, "space_full", got.code(t))
	}
	require.Equal(t, before, w.versions())
	require.Equal(t, 201, w.put("b", 0, "1234").status, "to the last byte")
	require.Equal(t, 200, w.do(w.token, "DELETE", byID(id)+"?purge=true", nil, "odin-base", "1").status)
	require.Equal(t, 201, w.put("c", 0, "123456").status, "what a purge freed")
}

func TestFileTooLarge_413(t *testing.T) {
	w := newWorld(t)
	w.limits.FileBytes = 5
	for _, got := range []answer{w.put("a", 0, "123456"),
		w.commit(`[{"op":"put","path":"a","base":0,"part":"p","size":6}]`, []part{{"p", "123456"}}),
		// What is said is not believed over what comes.
		w.commit(`[{"op":"put","path":"a","base":0,"part":"p","size":5}]`, []part{{"p", "123456"}})} {
		require.Contains(t, []string{"file_too_large", "invalid_request"}, got.code(t), "%s", got.body)
		require.Contains(t, []int{413, 400}, got.status)
	}
	require.Equal(t, "file_too_large", w.put("a", 0, "123456").code(t))
	require.Empty(t, w.versions())
	require.Equal(t, 201, w.put("a", 0, "12345").status)
}

func TestIdempotency_TheCommitsOwn(t *testing.T) {
	w := newWorld(t)
	first := w.put("a", 0, "one", "Idempotency-Key", "k1")
	require.Equal(t, 201, first.status, "%s", first.body)
	again := w.put("a", 0, "one", "Idempotency-Key", "k1")
	require.Equal(t, 201, again.status)
	require.Equal(t, string(first.body), string(again.body))
	require.Len(t, w.versions(), 1)
	require.Equal(t, "idempotency_conflict", w.put("a", 0, "two", "Idempotency-Key", "k1").code(t))
	id := first.json(t)["file"].(map[string]any)["id"].(string)
	for range 2 {
		got := w.do(w.token, "DELETE", at("a"), nil, "odin-base", "1", "Idempotency-Key", "k2")
		require.Equal(t, 200, got.status, "%s", got.body)
		require.Equal(t, 2.0, got.json(t)["commit"])
	}
	for range 2 {
		got := w.do(w.token, "DELETE", byID(id)+"?purge=true", nil, "odin-base", "1", "Idempotency-Key", "k3")
		require.Equal(t, 200, got.status, "%s", got.body)
		require.Equal(t, 3.0, got.json(t)["commit"])
	}
}

// Every route goes through the gate; a member reads as the installation allows and never writes.
func TestRoutes_Member(t *testing.T) {
	w := newWorld(t)
	id := w.file("a.md", 0, "one")
	_, owner := w.member("owner")
	_, reader := w.member("reader")
	space := root + "/" + w.user
	records := func() []any {
		got := w.get(root + "/me/access")
		require.Equal(t, 200, got.status)
		return got.json(t)["records"].([]any)
	}
	for _, c := range []struct {
		address string
		file    any
	}{
		{"/files/" + id, id}, {"/files/path:a.md", id}, {"/files/" + id + "/versions", id}, {"/files/" + id + "/facts", id}, {"/files", nil},
		{"/files?trash=1", nil},
	} {
		before := len(records())
		w.clock.Add(1e9)
		got := w.do(owner, "GET", space+c.address, nil)
		require.Equal(t, 200, got.status, "%s %s", c.address, got.body)
		after := records()
		require.Len(t, after, before+1, c.address)
		require.Equal(t, c.file, after[0].(map[string]any)["file"], c.address)
		require.Equal(t, "forbidden", w.do(reader, "GET", space+c.address, nil).code(t))
	}
	for _, c := range []struct{ method, address, body string }{
		{"PUT", "/files/path:a.md", "x"}, {"DELETE", "/files/" + id, ""}, {"DELETE", "/files/" + id + "?purge=true", ""},
		{"POST", "/files/" + id + "/move", `{"path":"b","base":1}`}, {"POST", "/files/" + id + "/restore", `{"base":1}`},
		{"POST", "/commits", ""},
	} {
		got := w.do(owner, c.method, space+c.address, strings.NewReader(c.body), "odin-base", "1", "Content-Type", "application/json")
		require.Equal(t, 403, got.status, "%s %s %s", c.method, c.address, got.body)
	}
	require.Equal(t, "one", string(w.get(byID(id)).body))
	// Another user, a key and an application get what the gate gives them.
	other := ids.New("usr")
	w.issuer.User(t, other, nil)
	stranger := w.issuer.Token(t, map[string]any{"sub": other})
	require.Equal(t, "space_not_found", w.do(stranger, "GET", space+"/files/"+id, nil).code(t))
	require.Equal(t, "space_not_found", w.do(w.issuer.Key(t, "muninn.shared.read"), "GET", space+"/files", nil).code(t))
	require.Equal(t, 200, w.do(w.issuer.AppToken(t, map[string]any{"sub": w.user}, "muninn.user"), "GET", root+"/me/files", nil).status)
	require.Equal(t, 403, w.do(w.issuer.AppToken(t, map[string]any{"sub": w.user}, "openid"), "GET", root+"/me/files", nil).status)
	own := w.issuer.KeyWith(t, map[string]any{"user": w.user}, "muninn.user")
	require.Equal(t, 201, w.do(own, "PUT", at("k"), strings.NewReader("x"), "odin-base", "0").status)
	acting := w.issuer.Key(t, "muninn.user", credential.ActForUser)
	require.Equal(t, 200, w.do(acting, "GET", root+"/me/files", nil, "odin-user", w.user).status)
	require.Equal(t, 401, w.do("", "GET", root+"/me/files", nil).status)
}

// A shared space's files, by the same routes.
func TestRoutes_Shared(t *testing.T) {
	w := newWorld(t)
	id := ids.New("spc")
	w.shared.m[id] = domain.SharedSpace{ID: id, Name: "s", Everyone: true}
	sid, err := space.NewID(w.tenant, id)
	require.NoError(t, err)
	_, err = w.gate.Creator.Create(t.Context(), sid)
	require.NoError(t, err)
	_, dev := w.member("developer")
	address := root + "/" + id + "/files/path:x"
	require.Equal(t, 201, w.do(dev, "PUT", address, strings.NewReader("x"), "odin-base", "0").status)
	require.Equal(t, "x", string(w.get(address).body))
	require.Equal(t, 403, w.do(w.token, "PUT", address, strings.NewReader("y"), "odin-base", "1").status)
	require.Empty(t, w.mem.under("/access/"))
}
