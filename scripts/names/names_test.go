//go:build names

// Package names is the trial of the names of objects in the S3 area of a space. scripts/README.md says how it is run.
package names

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
	"github.com/tink-crypto/tink-go/v2/daead/subtle"

	"github.com/iRavenIO/muninn/internal/seal"
)

const (
	headBytes = 4096 // the line of JSON before the bytes of an object, filled up with spaces
	atOnce    = 32   // writers, and readers of heads
	pageOf    = 1000
)

var plain32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// namer gives a part of a key its stored name. above is the key down to this part, with its last slash, and used is the length
// of the stored name of above.
type namer interface {
	name(above string, used int, part string) string
	// part opens a stored name, or tells that it cannot.
	part(above, name string) (string, bool)
}

type sealed struct{ siv *subtle.AESSIV }

func (s sealed) name(above string, _ int, part string) string {
	b, err := s.siv.EncryptDeterministically([]byte(part), []byte(above))
	if err != nil {
		panic(err)
	}
	return plain32.EncodeToString(b)
}

func (s sealed) part(above, name string) (string, bool) {
	b, err := plain32.DecodeString(name)
	if err != nil {
		return "", false
	}
	b, err = s.siv.DecryptDeterministically(b, []byte(above))
	return string(b), err == nil
}

type hashed struct{ key []byte }

func (h hashed) name(_ string, _ int, part string) string {
	m := hmac.New(sha256.New, h.key)
	m.Write([]byte(part))
	return plain32.EncodeToString(m.Sum(nil)[:20])
}

func (hashed) part(string, string) (string, bool) { return "", false }

const (
	longestPart  = 255 // of a stored name, in the store of the development stack
	sealedUpTo   = 600 // characters of a stored name; what comes after them is hashed
	hashedMarker = "-" // not in the alphabet of base32
)

// mixed seals a part while there is room for it and hashes it otherwise. The choice follows from the key down to the part, so
// every key of a folder gives the folder the same name.
type mixed struct {
	sealed
	hashed
}

func (m mixed) name(above string, used int, part string) string {
	if n := plain32.EncodedLen(len(part) + 16); n <= longestPart && used+1+n <= sealedUpTo {
		return m.sealed.name(above, used, part)
	}
	return hashedMarker + m.hashed.name(above, used, above+part)
}

func (m mixed) part(above, name string) (string, bool) {
	if strings.HasPrefix(name, hashedMarker) {
		return "", false
	}
	return m.sealed.part(above, name)
}

func stored(n namer, key string) string {
	var b strings.Builder
	b.WriteString("o")
	from := 0
	for p := range strings.SplitSeq(key, "/") {
		b.WriteString("/" + n.name(key[:from], b.Len(), p))
		from += len(p) + 1
	}
	return b.String()
}

// area is one space in one way of naming.
type area struct {
	c              *minio.Client
	bucket, prefix string
	key            []byte
	n              namer
	calls          atomic.Int64
}

// entry is a key or, with a slash at its end, a folder.
type entry struct {
	key, name, etag string
	size            int64
}

func (a *area) put(ctx context.Context, key string, absent bool) error {
	head, err := json.Marshal(map[string]string{"key": key, "type": "application/octet-stream", "md5": "d41d8cd98f00b204e9800998ecf8427e"})
	if err != nil {
		return err
	}
	head = append(head, bytes.Repeat([]byte(" "), headBytes-len(head))...)
	name := a.prefix + stored(a.n, key)
	o := minio.PutObjectOptions{ContentType: "application/octet-stream", DisableMultipart: true}
	if absent {
		o.SetMatchETagExcept("*")
	}
	a.calls.Add(1)
	_, err = a.c.PutObject(ctx, a.bucket, name, seal.Encrypt(a.key, name, bytes.NewReader(head)), seal.Size(headBytes), o)
	return err
}

// head reads the first line of an object.
func (a *area) head(ctx context.Context, name string) (map[string]string, error) {
	a.calls.Add(1)
	r, err := a.c.GetObject(ctx, a.bucket, a.prefix+name, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(seal.Decrypt(a.key, a.prefix+name, r))
	if err != nil {
		return nil, err
	}
	var out map[string]string
	return out, json.Unmarshal(b, &out)
}

// level lists one folder in the store: its objects and its folders, in the order of the store.
func (a *area) level(ctx context.Context, name string, each func(entry) error) error {
	core, token := minio.Core{Client: a.c}, ""
	for {
		a.calls.Add(1)
		r, err := core.ListObjectsV2(a.bucket, a.prefix+name+"/", "", token, "/", pageOf)
		if err != nil {
			return err
		}
		for _, o := range r.Contents {
			if err := each(entry{name: strings.TrimPrefix(o.Key, a.prefix), size: o.Size, etag: o.ETag}); err != nil {
				return err
			}
		}
		for _, p := range r.CommonPrefixes {
			if err := each(entry{name: strings.TrimSuffix(strings.TrimPrefix(p.Prefix, a.prefix), "/"), size: -1}); err != nil {
				return err
			}
		}
		if !r.IsTruncated {
			return ctx.Err()
		}
		token = r.NextContinuationToken
	}
}

// first is the least object under a folder.
func (a *area) first(ctx context.Context, name string) (string, error) {
	a.calls.Add(1)
	r, err := (&minio.Core{Client: a.c}).ListObjectsV2(a.bucket, a.prefix+name+"/", "", "", "", 1)
	if err != nil {
		return "", err
	}
	if len(r.Contents) == 0 {
		return "", errors.New("an empty folder")
	}
	return strings.TrimPrefix(r.Contents[0].Key, a.prefix), nil
}

// folder gives the keys of one folder after a key, in order: the least most of them, or all with most 0.
func (a *area) folder(ctx context.Context, above, name, after string, most int) ([]entry, error) {
	var out []entry
	add := func(e entry) {
		if e.key <= after && (e.size >= 0 || !strings.HasPrefix(after, e.key)) {
			return
		}
		out = append(out, e)
		// Twice as many are held before the greater half goes, so that the memory does not grow with the folder.
		if most > 0 && len(out) >= 2*most+pageOf {
			slices.SortFunc(out, byKey)
			out = slices.Delete(out, most, len(out))
		}
	}
	var unread []entry
	err := a.level(ctx, name, func(e entry) error {
		_, last, _ := cutLast(e.name)
		p, ok := a.n.part(above, last)
		if !ok {
			unread = append(unread, e)
			if len(unread) == pageOf {
				defer func() { unread = unread[:0] }()
				return a.learn(ctx, above, unread, add)
			}
			return nil
		}
		e.key = above + p
		if e.size < 0 {
			e.key += "/"
		}
		add(e)
		return nil
	})
	if err == nil {
		err = a.learn(ctx, above, unread, add)
	}
	slices.SortFunc(out, byKey)
	if most > 0 && len(out) > most {
		out = out[:most]
	}
	return out, err
}

// learn reads the keys of entries whose names cannot be opened.
func (a *area) learn(ctx context.Context, above string, es []entry, add func(entry)) error {
	err := together(len(es), func(i int) error {
		name, err := es[i].name, error(nil)
		if es[i].size < 0 {
			if name, err = a.first(ctx, name); err != nil {
				return err
			}
		}
		h, err := a.head(ctx, name)
		if err != nil {
			return err
		}
		es[i].key, es[i].etag = h["key"], h["md5"]
		if es[i].size < 0 {
			part, _, _ := strings.Cut(strings.TrimPrefix(h["key"], above), "/")
			es[i].key = above + part + "/"
		}
		return nil
	})
	for _, e := range es {
		add(e)
	}
	return err
}

// list walks the folders in the order of the keys and gives most objects after a key, or all with most 0.
func (a *area) list(ctx context.Context, above, name, after string, most int) ([]entry, error) {
	level, err := a.folder(ctx, above, name, after, most)
	if err != nil {
		return nil, err
	}
	var out []entry
	for _, e := range level {
		if e.size >= 0 {
			if e.key > after {
				out = append(out, e)
			}
		} else {
			left := 0
			if most > 0 {
				left = most - len(out)
			}
			in, err := a.list(ctx, e.key, e.name, after, left)
			if err != nil {
				return nil, err
			}
			out = append(out, in...)
		}
		if most > 0 && len(out) >= most {
			return out[:most], nil
		}
	}
	return out, nil
}

func byKey(x, y entry) int { return cmp.Compare(x.key, y.key) }

func cutLast(s string) (before, after string, ok bool) {
	i := strings.LastIndexByte(s, '/')
	return s[:max(i, 0)], s[i+1:], i >= 0
}

// together does n things, atOnce of them at a time.
func together(n int, do func(int) error) error {
	var next atomic.Int64
	errs := make([]error, atOnce)
	var wg sync.WaitGroup
	for w := range atOnce {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < n && errs[w] == nil; i = int(next.Add(1)) - 1 {
				errs[w] = do(i)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// measure tells the time, the calls to the store, and how far the heap grew above what it was.
func measure(t *testing.T, a *area, what string, do func() (int, error)) {
	t.Helper()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	before, most, stop := m.HeapInuse, uint64(0), make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				most = max(most, m.HeapInuse)
			}
		}
	})
	a.calls.Store(0)
	start := time.Now()
	n, err := do()
	took := time.Since(start)
	close(stop)
	wg.Wait()
	require.NoError(t, err, what)
	fmt.Printf("| %s | %d | %.2f s | %d | %.1f MB |\n", what, n, took.Seconds(), a.calls.Load(), float64(max(most, before)-before)/(1<<20))
}

// remove deletes what lies under a prefix, a page at a time.
func remove(c *minio.Client, bucket, prefix string) error {
	for {
		r, err := (&minio.Core{Client: c}).ListObjectsV2(bucket, prefix, "", "", "", pageOf)
		if err != nil || len(r.Contents) == 0 {
			return err
		}
		if err := together(len(r.Contents), func(i int) error {
			return c.RemoveObject(context.Background(), bucket, r.Contents[i].Key, minio.RemoveObjectOptions{})
		}); err != nil {
			return err
		}
	}
}

func keysOf(kind string, n int) []string {
	r, out := rand.New(rand.NewPCG(39, 1)), make([]string, n)
	for i := range out {
		word := strconv.FormatUint(r.Uint64(), 36)
		switch kind {
		case "flat":
			out[i] = fmt.Sprintf("result-%s-%06d.json", word, i)
		case "folders":
			out[i] = fmt.Sprintf("flow-%04d/step-%s-%06d.json", i%max(n/100, 1), word, i)
		case "long":
			out[i] = fmt.Sprintf("%s-%06d-%s", word, i, strings.Repeat("k", 900-len(word)-8))
		}
	}
	return out
}

func TestNames(t *testing.T) {
	n := 1000
	if v := os.Getenv("MUNINN_NAMES"); v != "" {
		var err error
		n, err = strconv.Atoi(v)
		require.NoError(t, err)
	}
	ctx, stack := context.Background(), testkit.Stack(t)
	u, err := url.Parse(stack.Var("DEV_OBJECT_STORE_ENDPOINT"))
	require.NoError(t, err)
	tr, err := minio.DefaultTransport(false)
	require.NoError(t, err)
	tr.MaxIdleConnsPerHost = 2 * atOnce
	c, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(stack.Var("DEV_OBJECT_STORE_ACCESS_KEY"),
		stack.Var("DEV_OBJECT_STORE_SECRET_KEY"), ""), Secure: u.Scheme == "https", Region: stack.Var("DEV_OBJECT_STORE_REGION"),
		BucketLookup: minio.BucketLookupPath, Transport: tr})
	require.NoError(t, err)
	bucket, root := stack.Var("DEV_OBJECT_STORE_BUCKET"), stack.Tenant+"/muninn/"
	t.Cleanup(func() { require.NoError(t, remove(c, bucket, root)) })

	space := bytes.Repeat([]byte{7}, 32)
	derive := func(size int) []byte {
		k, err := hkdf.Key(sha256.New, space, nil, "odin-muninn-s3-name-v1", size)
		require.NoError(t, err)
		return k
	}
	siv, err := subtle.NewAESSIV(derive(64))
	require.NoError(t, err)
	a, b := sealed{siv}, hashed{derive(32)}
	ways := []struct {
		name  string
		n     namer
		kinds []string
	}{{"A", a, []string{"flat", "folders"}}, {"B", b, []string{"flat", "folders", "long"}}, {"C", mixed{a, b}, []string{"flat", "folders", "long"}}}

	fmt.Println("| Case | Entries | Time | Calls to the store | Memory |\n|---|---|---|---|---|")
	for _, w := range ways {
		for _, kind := range w.kinds {
			if only := os.Getenv("MUNINN_NAMES_ONLY"); only != "" && !slices.Contains(strings.Split(only, ","), w.name+"-"+kind) {
				continue
			}
			a := &area{c: c, bucket: bucket, prefix: root + ids.New("usr") + "/", key: space, n: w.n}
			n := n
			if kind == "long" {
				n /= 10
			}
			keys := keysOf(kind, n)
			say := func(s string) string { return w.name + ", " + kind + ": " + s }
			measure(t, a, say("write"), func() (int, error) {
				return n, together(n, func(i int) error { return a.put(ctx, keys[i], false) })
			})
			slices.Sort(keys)
			check := func(from int, got []entry) {
				for i, e := range got {
					require.Equal(t, keys[from+i], e.key)
				}
			}
			measure(t, a, say("first page"), func() (int, error) {
				got, err := a.list(ctx, "", "o", "", pageOf)
				require.Len(t, got, min(pageOf, n))
				check(0, got)
				return len(got), err
			})
			measure(t, a, say("page from the middle"), func() (int, error) {
				got, err := a.list(ctx, "", "o", keys[n/2-1], pageOf)
				require.Len(t, got, min(pageOf, n-n/2))
				check(n/2, got)
				return len(got), err
			})
			if w.name == "C" {
				measure(t, a, say("first page, and the head of each object"), func() (int, error) {
					got, err := a.list(ctx, "", "o", "", pageOf)
					if err != nil {
						return 0, err
					}
					return len(got), together(len(got), func(i int) error { _, err := a.head(ctx, got[i].name); return err })
				})
			}
			measure(t, a, say("all, held at once"), func() (int, error) {
				got, err := a.list(ctx, "", "o", "", 0)
				require.Len(t, got, n)
				check(0, got)
				return len(got), err
			})
			if kind == "folders" {
				measure(t, a, say("the folders alone"), func() (int, error) {
					got, err := a.folder(ctx, "", "o", "", 0)
					return len(got), err
				})
			}
			var won, lost atomic.Int64
			var wg sync.WaitGroup
			for range 100 {
				wg.Go(func() {
					switch err := a.put(ctx, "once/only", true); {
					case err == nil:
						won.Add(1)
					case minio.ToErrorResponse(err).StatusCode == 412:
						lost.Add(1)
					}
				})
			}
			wg.Wait()
			fmt.Printf("| %s | %d won, %d were told 412 | | | |\n", say("put if absent, 100 callers"), won.Load(), lost.Load())
			require.EqualValues(t, 1, won.Load())
			// The next case meets a store as empty as this one did.
			require.NoError(t, remove(c, bucket, a.prefix))
		}
	}

	// How long a key may be. one is a key of a single part, deep one of parts of a single letter.
	takes := func(name string) bool {
		_, err := c.PutObject(ctx, bucket, root+name, strings.NewReader("x"), 1, minio.PutObjectOptions{DisableMultipart: true})
		return err == nil
	}
	search := func(shape func(int) string, top int) int {
		lo, hi := 0, top+1
		for hi-lo > 1 {
			if mid := (lo + hi) / 2; takes(shape(mid)) {
				lo = mid
			} else {
				hi = mid
			}
		}
		return lo
	}
	before := len(root) + len("usr_01234567890123456789012345/")
	fmt.Printf("\nlongest part of a stored name: %d\n", search(func(n int) string { return "l/" + strings.Repeat("a", n) }, 1100))
	fmt.Printf("longest whole stored name, in parts of 100: %d\n", len(root)+search(func(n int) string {
		var p []string
		for s := strings.Repeat("a", n); s != ""; s = s[min(100, len(s)):] {
			p = append(p, s[:min(100, len(s))])
		}
		return strings.Join(p, "/")
	}, 2000))
	for _, w := range ways {
		one := func(n int) string { return stored(w.n, strings.Repeat("k", n)) }
		deep := func(n int) string { return stored(w.n, strings.TrimSuffix(strings.Repeat("k/", n), "/")) }
		fmt.Printf("%s: longest key of one part %d bytes, deepest key %d parts; a key of 900 bytes has a stored name of %d characters; before the name of a space come %d\n",
			w.name, search(one, 1024), search(deep, 512), len(one(900)), before)
	}
}
