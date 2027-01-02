package s3_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/s3"
	"github.com/iRavenIO/muninn/internal/s3/sign"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/space/areatest"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/muninn/internal/who/whotest"
)

func init() {
	authz.RegisterRole("developer", "muninn.shared.read", "muninn.spaces.read", "muninn.shared.write")
	authz.RegisterRole("owner", "muninn.shared.read", "muninn.spaces.read", "muninn.content.read", "muninn.shared.write")
}

type keyService struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *keyService) Seal(_ context.Context, _ string, plain []byte, aad string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := ids.New("seal")
	s.m[out+aad] = string(plain)
	return out, nil
}

func (s *keyService) Open(_ context.Context, _, sealed, aad string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []byte(s.m[sealed+aad]), nil
}

type shared struct{ m map[string]domain.SharedSpace }

func (s shared) Get(_ context.Context, id string) (domain.SharedSpace, bool, error) {
	v, ok := s.m[id]
	return v, ok, nil
}

func (s shared) List(context.Context) ([]domain.SharedSpace, error) { return nil, nil }

type noConsent struct{ who.Consents }

func (noConsent) Live(context.Context, string, string, time.Time) (string, bool, error) {
	return "", false, nil
}

// world is the service over an object store in memory.
type world struct {
	t      *testing.T
	clock  *testkit.FakeClock
	store  objectStore
	issuer *testkit.Issuer
	shared shared
	door   *s3.Handlers
	base   string
	user   string
	token  string
	most   int64
}

type objectStore interface {
	space.Store
	space.AreaStore
}

func newWorld(t *testing.T) *world {
	t.Helper()
	s := &areatest.Store{}
	w := newWorldOn(t, s, time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
	s.Now = w.clock.Now
	return w
}

func newWorldOn(t *testing.T, store objectStore, now time.Time) *world {
	t.Helper()
	clk := testkit.Clock(now)
	c := testkit.Cache(clk)
	issuer := testkit.NewIssuer(t, c, clk)
	w := &world{t: t, clock: clk, store: store, issuer: issuer, shared: shared{map[string]domain.SharedSpace{}}, most: 1 << 30}
	keys := seal.NewKeys(&keyService{m: map[string]string{}}, clk, func() time.Duration { return 1000 * time.Hour })
	yes := func() bool { return true }
	limits := func(bool) space.Limits { return space.Limits{SpaceBytes: 1 << 30, FileBytes: 8 << 20} }
	gate := &who.Gate{
		Spaces: &space.Spaces{Objects: w.store, Cache: c, Queue: testkit.Queue(issuer.Tenant, clk), Keys: keys, Clock: clk, Conditional: yes,
			Limits: limits, CacheBytes: func() int64 { return 1 << 30 }, Hold: func() time.Duration { return 1000 * time.Hour },
			Areas: w.store, AreaBytes: func() int64 { return w.most }},
		Creator: &space.Creator{Objects: w.store, Keys: keys, Clock: clk, Conditional: yes},
		Users:   issuer.Verifier(), Shared: w.shared, Queue: testkit.Queue(issuer.Tenant, clk), Clock: clk, Tenant: issuer.Tenant,
		BaseURL: issuer.Base, MembersAccess: func() string { return "logged" }, ConsentHours: func() int64 { return 24 },
		Deleted: whotest.NobodyDeleted{}, Orders: &whotest.Orders{}, Templates: &whotest.Templates{}, Consents: noConsent{},
	}
	router := authz.NewRouter(authz.Deps{Limits: httpx.Limits{Product: "muninn", Cache: c, Clock: clk, Proxies: 1}, BaseURL: issuer.Base,
		InstallState: func(context.Context) (string, error) { return "installed", nil }, Verifier: issuer.Verifier()})
	w.door = &s3.Handlers{Gate: gate, Clock: clk}
	w.door.Routes(router)
	srv := httptest.NewServer(w.door.Front(router.Public()))
	t.Cleanup(srv.Close)
	w.base = srv.URL
	w.user = ids.New("usr")
	issuer.User(t, w.user, nil)
	w.token = issuer.Token(t, map[string]any{"sub": w.user})
	return w
}

type answer struct {
	status int
	header http.Header
	body   string
}

func (a answer) code(t *testing.T) string {
	t.Helper()
	var e struct {
		XMLName xml.Name `xml:"Error"`
		Code    string
	}
	require.NoError(t, xml.Unmarshal([]byte(a.body), &e), a.body)
	require.Equal(t, "application/xml", a.header.Get("Content-Type"))
	return e.Code
}

func mac(key []byte, text string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(text))
	return m.Sum(nil)
}

// request signs a call as the clients do. Headers come in pairs.
func (w *world) request(token, method, path, query, body string, headers ...string) *http.Request {
	w.t.Helper()
	u := w.base + "/muninn/s3/" + path
	if query != "" {
		u += "?" + query
	}
	r, err := http.NewRequestWithContext(w.t.Context(), method, u, strings.NewReader(body))
	require.NoError(w.t, err)
	sum := sha256.Sum256([]byte(body))
	at := w.clock.Now().UTC().Format("20060102T150405Z")
	r.Header.Set("X-Amz-Date", at)
	r.Header.Set("X-Amz-Security-Token", token)
	r.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(sum[:]))
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	signed := []string{"host"}
	for name := range r.Header {
		signed = append(signed, strings.ToLower(name))
	}
	slices.Sort(signed)
	text := method + "\n" + r.URL.EscapedPath() + "\n" + strings.ReplaceAll(r.URL.Query().Encode(), "+", "%20") + "\n"
	for _, name := range signed {
		v := r.Header.Get(name)
		if name == "host" {
			v = r.URL.Host
		}
		text += name + ":" + v + "\n"
	}
	text += "\n" + strings.Join(signed, ";") + "\n" + r.Header.Get("X-Amz-Content-Sha256")
	hash := sha256.Sum256([]byte(text))
	scope := at[:8] + "/odin/s3/aws4_request"
	key := mac(mac(mac(mac([]byte("AWS4"+sign.Secret(token)), at[:8]), "odin"), "s3"), "aws4_request")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=odin/"+scope+", SignedHeaders="+strings.Join(signed, ";")+", Signature="+
		hex.EncodeToString(mac(key, "AWS4-HMAC-SHA256\n"+at+"\n"+scope+"\n"+hex.EncodeToString(hash[:]))))
	return r
}

func (w *world) send(r *http.Request) answer {
	w.t.Helper()
	res, err := http.DefaultClient.Do(r)
	require.NoError(w.t, err)
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	require.NoError(w.t, err)
	return answer{res.StatusCode, res.Header, string(b)}
}

func (w *world) do(method, path, query, body string, headers ...string) answer {
	w.t.Helper()
	return w.send(w.request(w.token, method, path, query, body, headers...))
}

func TestDoor_AnObject(t *testing.T) {
	w := newWorld(t)
	a := w.do("PUT", "me/a/b%20c.txt", "", "hello world", "Content-Type", "text/plain", "X-Amz-Meta-From", "a test", "Cache-Control", "no-cache",
		"X-Amz-Checksum-Crc32", "DUoRhQ==")
	require.Equal(t, 200, a.status, a.body)
	tag := a.header.Get("ETag")
	require.Contains(t, tag, "-1\"")
	require.Equal(t, "DUoRhQ==", a.header.Get("X-Amz-Checksum-Crc32"))

	a = w.do("GET", "me/a/b%20c.txt", "x-id=GetObject", "")
	require.Equal(t, 200, a.status, a.body)
	require.Equal(t, "hello world", a.body)
	for name, v := range map[string]string{"ETag": tag, "Content-Type": "text/plain", "X-Amz-Meta-From": "a test", "Cache-Control": "no-cache",
		"Content-Length": "11", "Last-Modified": "Sun, 01 Mar 2026 12:00:00 GMT", "Content-Security-Policy": "default-src 'none'; sandbox"} {
		require.Equal(t, v, a.header.Get(name), name)
	}
	a = w.do("HEAD", "me/a/b%20c.txt", "", "")
	require.Equal(t, 200, a.status)
	require.Equal(t, "11", a.header.Get("Content-Length"))
	require.Empty(t, a.body)

	for want, got := range map[string]string{"bytes=0-4": "hello", "bytes=6-": "world", "bytes=-3": "rld", "bytes=6-99": "world"} {
		a = w.do("GET", "me/a/b%20c.txt", "", "", "Range", want)
		require.Equal(t, 206, a.status)
		require.Equal(t, got, a.body, want)
		require.True(t, strings.HasSuffix(a.header.Get("Content-Range"), "/11"))
	}
	for _, whole := range []string{"bytes=4-2", "bytes=0-1,3-4", "lines=1-2", "bytes=x-"} {
		require.Equal(t, "hello world", w.do("GET", "me/a/b%20c.txt", "", "", "Range", whole).body, whole)
	}
	for _, past := range []string{"bytes=11-", "bytes=-0"} {
		a = w.do("GET", "me/a/b%20c.txt", "", "", "Range", past)
		require.Equal(t, 416, a.status)
		require.Equal(t, "InvalidRange", a.code(t))
	}
	require.Equal(t, 304, w.do("GET", "me/a/b%20c.txt", "", "", "If-None-Match", tag).status)
	require.Equal(t, 200, w.do("GET", "me/a/b%20c.txt", "", "", "If-Match", tag).status)
	require.Equal(t, 412, w.do("GET", "me/a/b%20c.txt", "", "", "If-Match", `"other"`).status)

	require.Equal(t, 204, w.do("DELETE", "me/a/b%20c.txt", "", "").status)
	require.Equal(t, 204, w.do("DELETE", "me/a/b%20c.txt", "", "").status)
	a = w.do("GET", "me/a/b%20c.txt", "", "")
	require.Equal(t, 404, a.status)
	require.Equal(t, "NoSuchKey", a.code(t))
	a = w.do("HEAD", "me/a/b%20c.txt", "", "")
	require.Equal(t, 404, a.status)
	require.Empty(t, a.body)
}

// What does not agree with its sums leaves the object that was there.
func TestDoor_AWrongBodyIsNotKept(t *testing.T) {
	w := newWorld(t)
	require.Equal(t, 200, w.do("PUT", "me/a", "", "before").status)
	a := w.do("PUT", "me/a", "", "after", "X-Amz-Checksum-Crc32", "DUoRhQ==")
	require.Equal(t, 400, a.status)
	require.Equal(t, "BadDigest", a.code(t))
	a = w.do("PUT", "me/a", "", "after", "X-Amz-Content-Sha256", strings.Repeat("0", 64))
	require.Equal(t, 400, a.status, a.body)
	require.Equal(t, "before", w.do("GET", "me/a", "", "").body)
}

func TestDoor_Signature(t *testing.T) {
	w := newWorld(t)
	require.Equal(t, 200, w.do("PUT", "me/a", "", "x").status)
	refused := func(code string, status int, change func(*http.Request)) {
		t.Helper()
		r := w.request(w.token, "GET", "me/a", "", "")
		change(r)
		a := w.send(r)
		require.Equal(t, status, a.status, a.body)
		require.Equal(t, code, a.code(t))
	}
	refused("SignatureDoesNotMatch", 403, func(r *http.Request) { r.URL.Path = "/muninn/s3/me/b" })
	refused("AccessDenied", 403, func(r *http.Request) { r.Header.Set("X-Amz-Meta-A", "added on the way") })
	refused("RequestTimeTooSkewed", 403, func(*http.Request) { w.clock.Add(16 * time.Minute) })
	a := w.send(w.request("no-token", "GET", "me/a", "", ""))
	require.Equal(t, 403, a.status)
	require.Equal(t, "InvalidToken", a.code(t))
}

// A gateway puts the credential over the signature of a program that holds none.
func TestDoor_ABearerTokenInPlaceOfTheSignature(t *testing.T) {
	w := newWorld(t)
	bearer := func(token, method, key, body string, headers ...string) answer {
		r := w.request("what-the-program-sent", method, key, "", body, headers...)
		r.Header.Set("Authorization", "Bearer "+token)
		return w.send(r)
	}
	a := bearer(w.token, "PUT", "me/a", "hello world")
	require.Equal(t, 200, a.status, a.body)
	require.Equal(t, "hello world", bearer(w.token, "GET", "me/a", "").body)
	require.Equal(t, "hello world", w.do("GET", "me/a", "", "").body)

	a = bearer(w.token, "PUT", "me/a", "after", "X-Amz-Content-Sha256", strings.Repeat("0", 64))
	require.Equal(t, 400, a.status, a.body)
	require.Equal(t, "hello world", w.do("GET", "me/a", "", "").body)

	a = bearer("no-token", "GET", "me/a", "")
	require.Equal(t, 403, a.status)
	require.Equal(t, "InvalidToken", a.code(t))

	// The token of another person opens their own area only.
	other := ids.New("usr")
	w.issuer.User(t, other, nil)
	require.Equal(t, 404, bearer(w.issuer.Token(t, map[string]any{"sub": other}), "GET", "me/a", "").status)

	// The session token that the program sent counts for nothing.
	r := w.request(w.token, "GET", "me/a", "", "")
	r.Header.Set("Authorization", "Bearer no-token")
	require.Equal(t, 403, w.send(r).status)
}

func TestDoor_WhoReachesWhat(t *testing.T) {
	w := newWorld(t)
	require.Equal(t, 200, w.do("PUT", "me/a", "", "mine").status)
	other := ids.New("usr")
	w.issuer.User(t, other, nil)
	as := func(token, method, path string) (int, string) {
		t.Helper()
		body := ""
		if method == "PUT" {
			body = "new"
		}
		a := w.send(w.request(token, method, path, "", body))
		if a.status < 300 {
			return a.status, a.body
		}
		return a.status, a.code(t)
	}
	check := func(what, token, method, path string, status int, body string) {
		t.Helper()
		s, b := as(token, method, path)
		require.Equal(t, status, s, what+": "+b)
		require.Equal(t, body, b, what)
	}
	check("another user", w.issuer.Token(t, map[string]any{"sub": other}), "GET", w.user+"/a", 404, "NoSuchBucket")

	run := w.issuer.Run(t, w.user, ids.New("run"), nil, "muninn.user")
	check("a run", run, "GET", "me/a", 200, "mine")
	check("a run by the id", run, "GET", w.user+"/a", 200, "mine")
	check("a run writes", run, "PUT", "me/b", 200, "")
	check("a run of another", w.issuer.Run(t, other, ids.New("run"), nil, "muninn.user"), "GET", w.user+"/a", 404, "NoSuchBucket")
	check("a run without the scope", w.issuer.Run(t, w.user, ids.New("run"), nil, "huginn.call"), "GET", "me/a", 403, "AccessDenied")

	id := ids.New("spc")
	w.shared.m[id] = domain.SharedSpace{ID: id, Name: "All", Everyone: true}
	check("a run in a shared space", run, "GET", id+"/a", 404, "NoSuchBucket")

	member := ids.New("usr")
	owner := w.issuer.Token(t, map[string]any{"sub": member, "role": "owner"})
	keys := w.store.(*areatest.Store).Keys
	before := len(keys(""))
	check("a member reads", owner, "GET", w.user+"/a", 200, "mine")
	require.Greater(t, len(keys("")), before, "it is in the record")
	check("a member writes", owner, "PUT", w.user+"/a", 403, "AccessDenied")
	check("a member deletes", owner, "DELETE", w.user+"/a", 403, "AccessDenied")
	check("a member without the right", w.issuer.Token(t, map[string]any{"sub": member, "role": "developer"}), "GET", w.user+"/a", 403, "AccessDenied")
}

func TestDoor_OneOfAHundred(t *testing.T) { oneOfAHundred(t, newWorld(t)) }

func oneOfAHundred(t *testing.T, w *world) {
	t.Helper()
	require.Equal(t, 200, w.do("HEAD", "me", "", "").status)
	var won, lost atomic.Int64
	var all sync.WaitGroup
	reqs := make(chan *http.Request, 100)
	for i := range 100 {
		reqs <- w.request(w.token, "PUT", "me/lock", "", strconv.Itoa(i), "If-None-Match", "*")
	}
	close(reqs)
	for range 20 {
		all.Go(func() {
			for r := range reqs {
				res, err := http.DefaultClient.Do(r)
				if err != nil {
					continue
				}
				_ = res.Body.Close()
				switch res.StatusCode {
				case 200:
					won.Add(1)
				case 412:
					lost.Add(1)
				}
			}
		})
	}
	all.Wait()
	require.EqualValues(t, 1, won.Load())
	require.EqualValues(t, 99, lost.Load())
}

func TestDoor_List(t *testing.T) {
	w := newWorld(t)
	for _, key := range []string{"a", "a%20%2Bb", "f/1", "f/2", "g/h/1"} {
		require.Equal(t, 200, w.do("PUT", "me/"+key, "", key).status, key)
	}
	type page struct {
		Name, NextContinuationToken string
		IsTruncated                 bool
		KeyCount                    int
		Contents                    []struct {
			Key, ETag, LastModified string
			Size                    int
		}
		CommonPrefixes []struct{ Prefix string }
	}
	list := func(path, query string) (page, []string) {
		t.Helper()
		a := w.do("GET", path, "list-type=2"+query, "")
		require.Equal(t, 200, a.status, a.body)
		var p page
		require.NoError(t, xml.Unmarshal([]byte(a.body), &p))
		var got []string
		for _, c := range p.Contents {
			got = append(got, c.Key)
			require.NotEmpty(t, c.ETag)
			require.Equal(t, "2026-03-01T12:00:00.000Z", c.LastModified)
		}
		for _, c := range p.CommonPrefixes {
			got = append(got, c.Prefix)
		}
		require.Equal(t, len(got), p.KeyCount)
		return p, got
	}
	_, got := list("me", "")
	require.Equal(t, []string{"a", "a +b", "f/1", "f/2", "g/h/1"}, got)
	_, got = list("me/", "&delimiter=%2F&encoding-type=url")
	require.Equal(t, []string{"a", "a%20%2Bb", "f/", "g/"}, got)
	_, got = list("me", "&prefix=f%2F&start-after=f%2F1")
	require.Equal(t, []string{"f/2"}, got)
	var all []string
	more := ""
	for {
		p, got := list("me", "&max-keys=1&delimiter=%2F"+more)
		all = append(all, got...)
		if !p.IsTruncated {
			break
		}
		more = "&continuation-token=" + url.QueryEscape(p.NextContinuationToken)
	}
	require.Equal(t, []string{"a", "a +b", "f/", "g/"}, all)
}

func TestDoor_WhatItDoesNotDo(t *testing.T) {
	w := newWorld(t)
	no := func(status int, code string, a answer) {
		t.Helper()
		require.Equal(t, status, a.status, a.body)
		require.Equal(t, code, a.code(t))
	}
	no(501, "NotImplemented", w.do("POST", "me", "delete=", ""))
	no(501, "NotImplemented", w.do("POST", "me/a", "restore=", ""))
	no(404, "NoSuchUpload", w.do("PUT", "me/a", "partNumber=1&uploadId=x", ""))
	no(501, "NotImplemented", w.do("GET", "me", "uploads=&delimiter=%2F", ""))
	no(501, "NotImplemented", w.do("PUT", "me/a", "", "", "X-Amz-Copy-Source", "me/b"))
	no(501, "NotImplemented", w.do("PUT", "me/a", "", "", "X-Amz-Acl", "public-read"))
	no(501, "NotImplemented", w.do("PUT", "me/a", "", "", "If-Match", "x"))
	no(501, "NotImplemented", w.do("PUT", "me/", "", ""))
	no(501, "NotImplemented", w.do("PUT", "me", "versioning=", ""))
	no(501, "NotImplemented", w.do("DELETE", "me", "", ""))
	no(501, "NotImplemented", w.do("GET", "me", "", ""))
	no(501, "NotImplemented", w.do("GET", "me", "list-type=2&delimiter=x", ""))
	no(501, "NotImplemented", w.do("GET", "me/a", "versionId=1", ""))
	no(400, "InvalidArgument", w.do("GET", "me", "list-type=2&continuation-token=!", ""))
	no(400, "InvalidArgument", w.do("PUT", "me/a//b", "", ""))
	no(400, "InvalidArgument", w.do("PUT", "me/a/%2E%2E/b", "", ""))
	no(400, "MetadataTooLarge", w.do("PUT", "me/a", "", "", "X-Amz-Meta-A", strings.Repeat("x", 2049)))
	no(400, "KeyTooLongError", w.do("PUT", "me/"+strings.Repeat("a/", 60)+"a", "", ""))
	w.most = 5_000
	no(507, "space_full", w.do("PUT", "me/a", "", strings.Repeat("x", 1000)))
}

// A caller that sends nothing more does not hold the connection for ever, and leaves no object.
func TestDoor_AStalledPut(t *testing.T) {
	w := newWorld(t)
	w.door.Stall = 50 * time.Millisecond
	r := w.request(w.token, "PUT", "me/a", "", strings.Repeat("x", 100))
	from, to := io.Pipe()
	defer func() { _ = to.Close() }()
	r.Body, r.ContentLength = from, 100
	go func() { _, _ = to.Write(bytes.Repeat([]byte("x"), 10)) }()
	began := time.Now()
	if res, err := http.DefaultClient.Do(r); err == nil {
		require.NotEqual(t, 200, res.StatusCode)
		_ = res.Body.Close()
	}
	require.Less(t, time.Since(began), 10*time.Second)
	require.Equal(t, 404, w.do("GET", "me/a", "", "").status)
}

func TestDoor_Parts(t *testing.T) {
	w := newWorld(t)
	begin := func(key string) string {
		t.Helper()
		a := w.do("POST", "me/"+key, "uploads=", "", "Content-Type", "text/plain", "X-Amz-Meta-From", "parts", "X-Amz-Checksum-Algorithm", "CRC32")
		require.Equal(t, 200, a.status, a.body)
		var is struct{ Bucket, Key, UploadId string }
		require.NoError(t, xml.Unmarshal([]byte(a.body), &is))
		require.Equal(t, key, is.Key)
		return is.UploadId
	}
	part := func(key, id string, n int, body string, headers ...string) answer {
		t.Helper()
		return w.do("PUT", "me/"+key, "partNumber="+strconv.Itoa(n)+"&uploadId="+id, body, headers...)
	}
	named := func(tags ...string) string {
		out := `<CompleteMultipartUpload xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`
		for i, tag := range tags {
			out += "<Part><ETag>" + strings.ReplaceAll(tag, `"`, "&quot;") + "</ETag><PartNumber>" + strconv.Itoa(i+1) + "</PartNumber></Part>"
		}
		return out + "</CompleteMultipartUpload>"
	}
	id := begin("big")
	one := strings.Repeat("0123456789abcdef", 5<<16)
	first := part("big", id, 1, one)
	require.Equal(t, 200, first.status, first.body)
	require.Equal(t, 400, part("big", id, 2, "wrong", "X-Amz-Checksum-Crc32", "DUoRhQ==").status)
	second := part("big", id, 2, "hello world", "X-Amz-Checksum-Crc32", "DUoRhQ==")
	require.Equal(t, 200, second.status)
	require.Equal(t, "DUoRhQ==", second.header.Get("X-Amz-Checksum-Crc32"))
	require.Equal(t, 404, w.do("GET", "me/big", "", "").status)

	a := w.do("GET", "me/big", "uploadId="+id+"&max-parts=1", "")
	require.Contains(t, a.body, "<IsTruncated>true</IsTruncated><Part><PartNumber>1</PartNumber>")
	a = w.do("GET", "me/big", "uploadId="+id+"&part-number-marker=1", "")
	require.Contains(t, a.body, "<IsTruncated>false</IsTruncated><Part><PartNumber>2</PartNumber>")
	other := begin("another")
	a = w.do("GET", "me", "uploads=&max-uploads=1", "")
	require.Contains(t, a.body, "<NextKeyMarker>another</NextKeyMarker><NextUploadIdMarker>"+other+"<")
	a = w.do("GET", "me", "uploads=&key-marker=another", "")
	require.Contains(t, a.body, id)
	require.NotContains(t, a.body, other)

	tags := named(first.header.Get("ETag"), second.header.Get("ETag"))
	refused := func(status int, code, body string, headers ...string) {
		t.Helper()
		a := w.do("POST", "me/big", "uploadId="+id, body, headers...)
		require.Equal(t, status, a.status, a.body)
		require.Equal(t, code, a.code(t))
	}
	refused(400, "InvalidPart", named("x"))
	refused(400, "MalformedXML", "x")
	refused(400, "InvalidRequest", tags, "X-Amz-Mp-Object-Size", "1")
	refused(501, "NotImplemented", tags, "X-Amz-Checksum-Crc32", "DUoRhQ==")
	a = w.do("POST", "me/big", "uploadId="+id, tags, "If-None-Match", "*", "X-Amz-Mp-Object-Size", strconv.Itoa(len(one)+11))
	require.Equal(t, 200, a.status, a.body)
	got := w.do("GET", "me/big", "", "", "Range", "bytes=5242876-5242884")
	require.Equal(t, 206, got.status)
	require.Equal(t, "cdefhello", got.body)
	require.Equal(t, "parts", got.header.Get("X-Amz-Meta-From"))
	require.Contains(t, a.body, strings.Trim(got.header.Get("ETag"), `"`))
	require.Contains(t, w.do("GET", "me", "list-type=2", "").body, "<Size>5242891</Size>")

	require.Equal(t, 204, w.do("DELETE", "me/another", "uploadId="+other, "").status)
	a = w.do("DELETE", "me/another", "uploadId="+other, "")
	require.Equal(t, 404, a.status)
	require.Equal(t, "NoSuchUpload", a.code(t))
}

func TestDoor_RulesOfAge(t *testing.T) {
	w := newWorld(t)
	rule := func(more string) string {
		return "<LifecycleConfiguration><Rule><ID>tmp</ID><Status>Enabled</Status>" + more + "</Rule></LifecycleConfiguration>"
	}
	good := "<Filter><Prefix>tmp/</Prefix></Filter><Expiration><Days>1</Days></Expiration>"
	a := w.do("GET", "me", "lifecycle=", "")
	require.Equal(t, 404, a.status)
	require.Equal(t, "NoSuchLifecycleConfiguration", a.code(t))
	require.Equal(t, 200, w.do("PUT", "me", "lifecycle=", rule(good)).status)
	a = w.do("GET", "me/", "lifecycle=", "")
	require.Contains(t, a.body, "<Rule><ID>tmp</ID><Filter><Prefix>tmp/</Prefix></Filter><Status>Enabled</Status><Expiration><Days>1</Days></Expiration></Rule>")
	for body, code := range map[string]string{
		"x": "MalformedXML",
		"<LifecycleConfiguration></LifecycleConfiguration>":                                            "InvalidArgument",
		rule("<Filter></Filter>"):                                                                      "InvalidArgument",
		rule("<Expiration><Days>1</Days></Expiration>"):                                                "InvalidArgument",
		rule("<Filter></Filter><Expiration><Days>0</Days></Expiration>"):                               "InvalidArgument",
		rule("<Filter></Filter><Expiration><Date>2027-01-01</Date></Expiration>"):                      "NotImplemented",
		rule("<Filter><Tag><Key>a</Key></Tag></Filter>"):                                               "NotImplemented",
		rule(good + "<Transition><Days>1</Days></Transition>"):                                         "NotImplemented",
		"<LifecycleConfiguration>" + strings.Repeat("<Rule></Rule>", 21) + "</LifecycleConfiguration>": "InvalidArgument",
	} {
		a := w.do("PUT", "me", "lifecycle=", body)
		require.Equal(t, code, a.code(t), body)
	}
	require.Contains(t, w.do("GET", "me", "lifecycle=", "").body, "tmp/", "what is refused changes nothing")
	require.Equal(t, 204, w.do("DELETE", "me", "lifecycle=", "").status)
	require.Equal(t, 404, w.do("GET", "me", "lifecycle=", "").status)

	member := w.issuer.Token(t, map[string]any{"sub": ids.New("usr"), "role": "owner"})
	require.Equal(t, 403, w.send(w.request(member, "PUT", w.user, "lifecycle=", rule(good))).status)
}
