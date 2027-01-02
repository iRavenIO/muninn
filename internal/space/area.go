package space

import (
	"bytes"
	"context"
	_ "embed" // the script
	"encoding/json"
	"errors"
	"io"
	"iter"
	"strconv"
	"strings"
	"time"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"

	"github.com/iRavenIO/muninn/internal/seal"
)

// areaDir holds the area of a space: plain objects by their keys, with no commit, no version and no index. It goes with the space.
const areaDir = "s3/"

// The first line of each object holds what belongs to it beside its bytes. Its size is fixed, so that the size of an object follows
// from the list of the store.
const (
	headBytes = 4096
	// pointerBytes is the whole of an object that came in parts: shorter than any other, so that a list knows it by its size.
	pointerBytes = headBytes - 1
	firstPiece   = 20 + 1<<20 + 16 // the sealed form of the first piece of an object, and what stands before it
)

var (
	// ErrHead says that an object has more beside its bytes than fits.
	ErrHead = errors.New("space: too much metadata")
	// ErrAreaKey and ErrAreaLong are about the key of an object in an area.
	ErrAreaKey, ErrAreaLong = errAreaKey, errAreaLong
	// ErrCondition says that the object store cannot put an object only if it is absent.
	ErrCondition = errors.New("space: the object store honours no condition")
)

// AreaStore is what the area of a space needs of the object store.
type AreaStore interface {
	PutTold(ctx context.Context, key string, r io.Reader, size int64) (etag string, err error)
	PutIfAbsentTold(ctx context.Context, key string, r io.Reader, size int64) (etag string, put bool, err error)
	GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	Stat(ctx context.Context, key string) (blob.Object, error)
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix, after string) ([]blob.Object, error)
	Folder(ctx context.Context, prefix string) iter.Seq2[blob.Object, error]
}

// HeadForm is the number of the form of the first line (forms.txt).
const HeadForm = 1

// Head is what belongs to an object beside its bytes.
type Head struct {
	V int `json:"v"`
	// Key is that of the object. It is kept here because a long one cannot be read from the name.
	Key []byte `json:"key"`
	// Headers are those that describe the bytes, such as Content-Type, and Meta is the caller's own.
	Headers map[string]string `json:"headers,omitempty"`
	Meta    map[string]string `json:"meta,omitempty"`
	// Parts says that the bytes came in parts, and where they are.
	Parts *composed `json:"parts,omitempty"`
}

// line is the first line of an object, filled up to a number of bytes.
func (h Head) line(size int) ([]byte, error) {
	b, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	if len(b) > size {
		return nil, ErrHead
	}
	return append(b, bytes.Repeat([]byte(" "), size-len(b))...), nil
}

// AreaObject is one object of an area.
type AreaObject struct {
	Key      string
	Size     int64
	Modified time.Time
	// ETag changes with each put. It is no MD5 of the bytes, and its form says so.
	ETag string
	Head Head
}

// Area reads the area of a space.
type Area struct{ sp *Space }

// Area gives the area of the space.
func (sp *Space) Area() *Area { return &Area{sp} }

func (a *Area) store() AreaStore { return a.sp.s.Areas }

// at gives where an object is in the store, and the full name that it is bound to.
func (a *Area) at(name string) (key, full string) {
	return a.sp.id.Key(areaDir + name), a.sp.id.Object(areaDir + name)
}

// named opens the key of the space and gives the names of the area. The caller clears the key.
func (a *Area) named(ctx context.Context) ([]byte, names, error) {
	key, err := a.sp.key(ctx)
	if err != nil {
		return nil, names{}, err
	}
	n, err := newNames(key)
	if err != nil {
		clear(key)
	}
	return key, n, err
}

// areaTag is the ETag of a stored object in the form that says that it is no MD5.
func areaTag(stored string) string {
	if strings.Contains(stored, "-") {
		return stored
	}
	return stored + "-1"
}

// inParts is the size of an object that came in parts, as long as only the store was asked.
const inParts = -1

func told(o blob.Object) (AreaObject, error) {
	n, err := seal.PlainSize(o.Size)
	if err == nil && n == pointerBytes {
		return AreaObject{Size: inParts, Modified: o.Modified, ETag: areaTag(o.ETag)}, nil
	}
	if err != nil || n < headBytes {
		return AreaObject{}, errs.New("internal_error")
	}
	return AreaObject{Size: n - headBytes, Modified: o.Modified, ETag: areaTag(o.ETag)}, nil
}

// Opened is an object whose first line was read. The bytes come from Range.
type Opened struct {
	AreaObject
	a         *Area
	ctx       context.Context
	key       []byte
	at, full  string
	size      int64
	beginning []byte
	rest      *ranged
	joined    *across // what is read of the parts
}

// again is how often an object is opened anew that was written over meanwhile.
const again = 3

// Open finds an object. The caller closes it. One that is not there is not_found.
func (a *Area) Open(ctx context.Context, key string) (*Opened, error) {
	k, n, err := a.named(ctx)
	if err != nil {
		return nil, err
	}
	name, err := n.object(key)
	if err != nil {
		clear(k)
		return nil, err
	}
	o, err := a.open(ctx, k, name)
	if err != nil {
		clear(k)
		return nil, err
	}
	return o, nil
}

func (a *Area) open(ctx context.Context, key []byte, name string) (*Opened, error) {
	o := &Opened{a: a, key: key}
	o.at, o.full = a.at(name)
	return o, o.look(ctx)
}

// look asks the store for the object and reads its head.
func (o *Opened) look(ctx context.Context) error {
	a := o.a
	o.ctx = ctx
	for try := 1; ; try++ {
		stat, err := a.store().Stat(ctx, o.at)
		if err != nil {
			return err
		}
		if o.AreaObject, err = told(stat); err == nil {
			o.size = stat.Size
			err = o.first(ctx)
		}
		if err == nil {
			return nil
		}
		if try == again || ctx.Err() != nil {
			return err
		}
		if now, second := a.store().Stat(ctx, o.at); second != nil || now.ETag == stat.ETag {
			return errors.Join(second, err)
		}
	}
}

// first reads the first piece of the object, and the line in it.
func (o *Opened) first(ctx context.Context) error {
	from, err := o.a.store().GetRange(ctx, o.at, 0, min(o.size, firstPiece))
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	if o.beginning, err = io.ReadAll(from); err != nil {
		return errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	head := int64(headBytes)
	if o.Size == inParts {
		head = pointerBytes
	}
	o.rest = &ranged{ctx: ctx, store: o.a.store(), key: o.at, size: o.size}
	r, err := seal.DecryptRange(o.key, o.full, o, o.size, 0, head)
	if err != nil {
		return areaFault(err)
	}
	line, err := io.ReadAll(r)
	if err != nil {
		return areaFault(err)
	}
	o.Head = Head{}
	if err := json.Unmarshal(line, &o.Head); err != nil || o.Head.V != HeadForm || (o.Head.Parts != nil) != (o.Size == inParts) {
		return errs.New("internal_error")
	}
	if o.Head.Parts != nil {
		o.Size = o.Head.Parts.Size
	}
	o.Key = string(o.Head.Key)
	return nil
}

// ReadAt gives sealed bytes: those of the first piece from memory, and the others from the store.
func (o *Opened) ReadAt(p []byte, off int64) (int, error) {
	if off >= 0 && off+int64(len(p)) <= int64(len(o.beginning)) {
		return copy(p, o.beginning[off:]), nil
	}
	return o.rest.ReadAt(p, off)
}

// Range gives the bytes from to to, not with to.
func (o *Opened) Range(from, to int64) (io.Reader, error) {
	if from == to {
		return strings.NewReader(""), nil
	}
	if o.Head.Parts != nil {
		r, err := o.across(from, to)
		if err != nil {
			return nil, err
		}
		o.joined = r
		return faulty{r}, nil
	}
	r, err := seal.DecryptRange(o.key, o.full, o, o.size, from+headBytes, to+headBytes)
	if err != nil {
		return nil, areaFault(err)
	}
	return faulty{r}, nil
}

// Close drops the key and the stream.
func (o *Opened) Close() error {
	clear(o.key)
	if o.joined != nil {
		o.joined.close()
	}
	return o.rest.Close()
}

type faulty struct{ io.Reader }

func (f faulty) Read(p []byte) (int, error) {
	n, err := f.Reader.Read(p)
	if err != nil && err != io.EOF {
		err = areaFault(err)
	}
	return n, err
}

// areaFault tells a store that fails from an object that is wrong. Such an object may also be one that is written over just now, so
// it raises no alert.
func areaFault(err error) error {
	if errors.Is(err, seal.ErrSource) {
		return errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	return errs.New("internal_error")
}

// AreaWriter also changes the area.
type AreaWriter struct{ Area }

// AreaWriter gives the area of the space to a caller that may write.
func (sp *Space) AreaWriter() *AreaWriter { return &AreaWriter{Area{sp}} }

// body keeps the fault of what it reads: the store tells only of its own.
type body struct {
	io.Reader
	err error
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil && err != io.EOF {
		b.err = err
	}
	return n, err
}

// Put stores an object of a known size. With absent it does so only if there is none, and tells whether it did. A fault of from
// leaves what was there before.
func (w *AreaWriter) Put(ctx context.Context, key string, h Head, from io.Reader, size int64, absent bool) (etag string, put bool, err error) {
	if absent && !w.sp.s.Conditional() {
		return "", false, ErrCondition
	}
	k, n, err := w.named(ctx)
	if err != nil {
		return "", false, err
	}
	defer clear(k)
	name, err := n.object(key)
	if err != nil {
		return "", false, err
	}
	h.V, h.Key = HeadForm, []byte(key)
	line, err := h.line(headBytes)
	if err != nil {
		return "", false, err
	}
	total := seal.Size(size + headBytes)
	if err := w.room(ctx, total); err != nil {
		return "", false, err
	}
	before, found := w.composed(ctx, k, name)
	at, full := w.at(name)
	b := &body{Reader: from}
	sealed := seal.Encrypt(k, full, io.MultiReader(bytes.NewReader(line), b))
	if absent {
		etag, put, err = w.store().PutIfAbsentTold(ctx, at, sealed, total)
	} else {
		etag, err = w.store().PutTold(ctx, at, sealed, total)
		put = err == nil
	}
	if b.err != nil {
		return "", false, b.err
	}
	if err != nil || !put {
		return "", false, err
	}
	w.grew(ctx, total)
	if found {
		// The object is there, so a fault here is not the caller's. What is left is found by its age.
		_ = w.drop(ctx, before.Head.Parts.Upload)
	}
	return areaTag(etag), true, nil
}

// Delete removes an object. One that is not there is success.
func (w *AreaWriter) Delete(ctx context.Context, key string) error {
	k, n, err := w.named(ctx)
	if err != nil {
		return err
	}
	defer clear(k)
	name, err := n.object(key)
	if err != nil {
		return err
	}
	before, found := w.composed(ctx, k, name)
	at, _ := w.at(name)
	// Proof: the caller may write the area, and nothing but the caller names its objects.
	if err := w.store().Delete(ctx, at); err != nil || !found {
		return err
	}
	return w.drop(ctx, before.Head.Parts.Upload)
}

// sumFor is how long the sum of an area is kept in the cache. It only grows there: what was written over or deleted comes out of it
// with the next count.
const sumFor = 10 * time.Minute

func (w *AreaWriter) sumKey() string { return cache.Key("muninn", "area", w.sp.id.Owner()) }

// room tells whether more bytes fit into the area. It refuses only after it has counted.
func (w *AreaWriter) room(ctx context.Context, more int64) error {
	most := w.sp.s.AreaBytes()
	if v, found, err := w.sp.s.Cache.Get(ctx, w.sumKey()); err == nil && found {
		if sum, err := strconv.ParseInt(v, 10, 64); err == nil && sum+more <= most {
			return nil
		}
	}
	var sum int64
	// Everything of an area begins so: the objects, the parts and the open uploads.
	prefix, after := w.sp.id.Key("s3"), ""
	for {
		page, err := w.store().List(ctx, prefix, after)
		if err != nil {
			return err
		}
		for _, o := range page {
			sum, after = sum+o.Size, o.Key
		}
		if len(page) < 1000 {
			break
		}
	}
	// Without a cache each put counts anew.
	_ = w.sp.s.Cache.Set(ctx, w.sumKey(), strconv.FormatInt(sum, 10), sumFor)
	if sum+more > most {
		return errs.New("space_full", map[string]any{"reason": "s3"})
	}
	return nil
}

//go:embed area.lua
var growSource string

var grow = cache.NewScript(growSource)

func (w *AreaWriter) grew(ctx context.Context, by int64) {
	// A sum that is too small for a while is no harm: the next count is right again.
	_, _ = w.sp.s.Cache.Run(context.WithoutCancel(ctx), grow, []string{w.sumKey()}, by)
}
