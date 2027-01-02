package space

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"

	"github.com/iRavenIO/muninn/internal/seal"
)

// An upload in parts. While it is open it has an object in openDir, which holds the head of the object to be. Its parts lie in its
// own folder of partsDir, each under a name that is never used twice, so nothing that was written is ever written over. To complete
// it writes the list of the parts into that folder, and then the object itself, which holds no bytes and names the upload.
const (
	openDir  = "s3o/"
	partsDir = "s3u/"
	listName = "list"

	uploadPrefix, partPrefix = "upl", "prt"

	// MostParts and LeastPart are the bounds of S3. The last part may be smaller.
	MostParts = 10_000
	LeastPart = 5 << 20

	// completing is how long one caller may complete or end an upload before another may.
	completing = 2 * time.Minute
)

var (
	// ErrNoUpload says that there is no open upload with this id for this key.
	ErrNoUpload = errors.New("space: no such upload")
	// ErrPart, ErrPartOrder and ErrPartSmall refuse the list that completes an upload.
	ErrPart      = errors.New("space: a part that is not there")
	ErrPartOrder = errors.New("space: the parts are not in their order")
	ErrPartSmall = errors.New("space: a part is too small")
	ErrPartSum   = errors.New("space: the parts have another size together than was said")
)

// composed is what the head of an object says that came in parts.
type composed struct {
	Upload string `json:"upload"`
	Size   int64  `json:"size"`
}

// partList is the object listName of an upload.
type partList struct {
	V     int          `json:"v"`
	Key   []byte       `json:"key"`
	Parts []listedPart `json:"parts"`
}

type listedPart struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// Part is one part that was stored, or that a caller names to complete an upload.
type Part struct {
	Number   int
	ETag     string
	Size     int64
	Modified time.Time
	name     string
}

// Upload is one that is open.
type Upload struct {
	Key, ID string
	Began   time.Time
}

// place gives where something of the area beside its objects is, and the full name that it is bound to.
func (a *Area) place(name string) (key, full string) { return a.sp.id.Key(name), a.sp.id.Object(name) }

func (a *Area) small(ctx context.Context, key []byte, name string) ([]byte, error) {
	at, full := a.place(name)
	stat, err := a.store().Stat(ctx, at)
	if err != nil {
		return nil, err
	}
	from, err := a.store().GetRange(ctx, at, 0, stat.Size)
	if err != nil {
		return nil, err
	}
	defer func() { _ = from.Close() }()
	b, err := io.ReadAll(seal.Decrypt(key, full, from))
	if err != nil {
		return nil, areaFault(err)
	}
	return b, nil
}

func (w *AreaWriter) putSmall(ctx context.Context, key []byte, name string, b []byte) error {
	at, full := w.place(name)
	_, err := w.store().PutTold(ctx, at, seal.Encrypt(key, full, bytes.NewReader(b)), seal.Size(int64(len(b))))
	return err
}

// opened gives the head that an upload was begun with.
func (a *Area) opened(ctx context.Context, k []byte, key, id string) (Head, error) {
	var h Head
	if !ids.Valid(id, uploadPrefix) {
		return h, ErrNoUpload
	}
	b, err := a.small(ctx, k, openDir+id)
	if errs.Is(err, "not_found") {
		return h, ErrNoUpload
	}
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(b, &h); err != nil || h.V != HeadForm {
		return h, errs.New("internal_error")
	}
	if key != "" && string(h.Key) != key {
		return h, ErrNoUpload
	}
	return h, nil
}

// Begin opens an upload in parts.
func (w *AreaWriter) Begin(ctx context.Context, key string, h Head) (string, error) {
	k, n, err := w.named(ctx)
	if err != nil {
		return "", err
	}
	defer clear(k)
	if _, err := n.object(key); err != nil {
		return "", err
	}
	id := ids.New(uploadPrefix)
	h.V, h.Key = HeadForm, []byte(key)
	// It must still fit with what completing adds.
	h.Parts = &composed{id, math.MaxInt64}
	if _, err := h.line(pointerBytes); err != nil {
		return "", err
	}
	h.Parts = nil
	line, err := h.line(headBytes)
	if err != nil {
		return "", err
	}
	if err := w.room(ctx, seal.Size(headBytes)); err != nil {
		return "", err
	}
	return id, w.putSmall(ctx, k, openDir+id, line)
}

// PutPart stores one part. Another with the same number stays beside it, until the upload is completed with one of them.
func (w *AreaWriter) PutPart(ctx context.Context, key, id string, number int, from io.Reader, size int64) (string, error) {
	if number < 1 || number > MostParts {
		return "", ErrPart
	}
	k, _, err := w.named(ctx)
	if err != nil {
		return "", err
	}
	defer clear(k)
	if _, err := w.opened(ctx, k, key, id); err != nil {
		return "", err
	}
	total := seal.Size(size)
	if err := w.room(ctx, total); err != nil {
		return "", err
	}
	at, full := w.place(partsDir + id + "/" + fmt.Sprintf("%05d-", number) + ids.New(partPrefix))
	b := &body{Reader: from}
	tag, err := w.store().PutTold(ctx, at, seal.Encrypt(k, full, b), total)
	if b.err != nil {
		return "", b.err
	}
	if err != nil {
		return "", err
	}
	w.grew(ctx, total)
	// The upload may have ended meanwhile, and what ended it did not see this part.
	if _, err := w.opened(ctx, k, key, id); errors.Is(err, ErrNoUpload) {
		// Proof: the name was made above, and no list can name a part whose ETag nobody was told.
		return "", errors.Join(err, w.store().Delete(context.WithoutCancel(ctx), at))
	} else if err != nil {
		return "", err
	}
	return areaTag(tag), nil
}

// parts gives all that was stored for an upload, by their numbers and then by their age.
func (a *Area) parts(ctx context.Context, id string) ([]Part, error) {
	at, _ := a.place(partsDir + id + "/")
	var out []Part
	for o, err := range a.store().Folder(ctx, at) {
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(o.Key, at)
		number, rest, ok := strings.Cut(name, "-")
		n, err := strconv.Atoi(number)
		if !ok || err != nil || !ids.Valid(rest, partPrefix) {
			continue
		}
		size, err := seal.PlainSize(o.Size)
		if err != nil {
			return nil, errs.New("internal_error")
		}
		out = append(out, Part{n, areaTag(o.ETag), size, o.Modified, name})
	}
	slices.SortFunc(out, func(x, y Part) int { return cmp.Or(x.Number-y.Number, strings.Compare(x.name, y.name)) })
	return out, nil
}

// Parts gives the newest part of each number of an open upload.
func (a *Area) Parts(ctx context.Context, key, id string) ([]Part, error) {
	k, _, err := a.named(ctx)
	if err != nil {
		return nil, err
	}
	defer clear(k)
	if _, err := a.opened(ctx, k, key, id); err != nil {
		return nil, err
	}
	all, err := a.parts(ctx, id)
	var out []Part
	for _, p := range all {
		if n := len(out); n > 0 && out[n-1].Number == p.Number {
			out[n-1] = p
		} else {
			out = append(out, p)
		}
	}
	return out, err
}

// Uploads gives the open uploads whose keys begin with prefix, in the order of the keys and then of their age.
func (a *Area) Uploads(ctx context.Context, prefix string) ([]Upload, error) {
	k, _, err := a.named(ctx)
	if err != nil {
		return nil, err
	}
	defer clear(k)
	at, _ := a.place(openDir)
	var out []Upload
	for o, err := range a.store().Folder(ctx, at) {
		if err != nil {
			return nil, err
		}
		if id := strings.TrimPrefix(o.Key, at); ids.Valid(id, uploadPrefix) {
			out = append(out, Upload{ID: id, Began: o.Modified})
		}
	}
	if err := atOnce(len(out), func(i int) error {
		h, err := a.opened(ctx, k, "", out[i].ID)
		out[i].Key = string(h.Key)
		if errors.Is(err, ErrNoUpload) {
			return nil // it ended meanwhile, and has no key
		}
		return err
	}); err != nil {
		return nil, err
	}
	out = slices.DeleteFunc(out, func(u Upload) bool { return u.Key == "" || !strings.HasPrefix(u.Key, prefix) })
	slices.SortFunc(out, func(x, y Upload) int { return cmp.Or(cmp.Compare(x.Key, y.Key), cmp.Compare(x.ID, y.ID)) })
	return out, nil
}

// atOnce does a number of things, some of them at the same time, and gives the first fault.
func atOnce(n int, do func(i int) error) error {
	faults := make([]error, n)
	var work sync.WaitGroup
	slot := make(chan struct{}, headsAtOnce)
	for i := range n {
		slot <- struct{}{}
		work.Go(func() {
			defer func() { <-slot }()
			faults[i] = do(i)
		})
	}
	work.Wait()
	for _, err := range faults {
		if err != nil {
			return err
		}
	}
	return nil
}

// alone keeps others from completing or ending the same upload. Without it one that comes late could name parts that are gone.
func (w *AreaWriter) alone(ctx context.Context, id string) (func(), error) {
	key := cache.Key("muninn", "area_upload", id)
	took, err := w.sp.s.Cache.SetNX(ctx, key, "1", completing)
	if err != nil {
		return nil, err
	}
	if !took {
		return nil, errs.New("rate_limited", map[string]any{"retry_after": 1})
	}
	return func() { _ = w.sp.s.Cache.Del(context.WithoutCancel(ctx), key) }, nil
}

// Complete makes an object of the parts that the caller names, by their numbers and ETags. No byte is copied. With absent it does so
// only if there is no object, and tells whether it did; the upload then stays open. whole is the size that the caller expects, or -1.
func (w *AreaWriter) Complete(ctx context.Context, key, id string, named []Part, whole int64, absent bool) (etag string, size int64, put bool, err error) {
	fail := func(err error) (string, int64, bool, error) { return "", 0, false, err }
	if absent && !w.sp.s.Conditional() {
		return fail(ErrCondition)
	}
	if !ids.Valid(id, uploadPrefix) {
		return fail(ErrNoUpload)
	}
	k, n, err := w.named(ctx)
	if err != nil {
		return fail(err)
	}
	defer clear(k)
	name, err := n.object(key)
	if err != nil {
		return fail(err)
	}
	release, err := w.alone(ctx, id)
	if err != nil {
		return fail(err)
	}
	defer release()
	before, found := w.composed(ctx, k, name)
	if found && before.Head.Parts.Upload == id {
		// It was completed, and the caller did not get the answer.
		w.ended(ctx, id, nil)
		return before.ETag, before.Size, true, nil
	}
	h, err := w.opened(ctx, k, key, id)
	if err != nil {
		return fail(err)
	}
	stored, err := w.parts(ctx, id)
	if err != nil {
		return fail(err)
	}
	list, size, err := choose(stored, named)
	if err != nil {
		return fail(err)
	}
	if whole >= 0 && whole != size {
		return fail(ErrPartSum)
	}
	b, err := json.Marshal(partList{HeadForm, []byte(key), list})
	if err != nil {
		return fail(err)
	}
	if err := w.putSmall(ctx, k, partsDir+id+"/"+listName, b); err != nil {
		return fail(err)
	}
	h.Parts = &composed{id, size}
	line, err := h.line(pointerBytes)
	if err != nil {
		return fail(err)
	}
	at, full := w.at(name)
	sealed, total := seal.Encrypt(k, full, bytes.NewReader(line)), seal.Size(pointerBytes)
	if absent {
		etag, put, err = w.store().PutIfAbsentTold(ctx, at, sealed, total)
	} else {
		etag, err = w.store().PutTold(ctx, at, sealed, total)
		put = err == nil
	}
	if err != nil || !put {
		return fail(err)
	}
	w.grew(ctx, total+seal.Size(int64(len(b))))
	w.ended(ctx, id, list)
	if found {
		_ = w.drop(ctx, before.Head.Parts.Upload) // what is left is found by its age
	}
	return areaTag(etag), size, true, nil
}

// choose finds the parts that a caller names.
func choose(stored, named []Part) (out []listedPart, size int64, err error) {
	if len(named) == 0 || len(named) > MostParts {
		return nil, 0, ErrPart
	}
	type one struct {
		number int
		tag    string
	}
	by := make(map[one]Part, len(stored))
	for _, p := range stored {
		by[one{p.Number, p.ETag}] = p
	}
	if !slices.IsSortedFunc(named, func(x, y Part) int { return cmp.Or(x.Number-y.Number, 1) }) {
		return nil, 0, ErrPartOrder
	}
	for i, want := range named {
		p, ok := by[one{want.Number, want.ETag}]
		if !ok {
			return nil, 0, ErrPart
		}
		if p.Size < LeastPart && i < len(named)-1 {
			return nil, 0, ErrPartSmall
		}
		out = append(out, listedPart{p.name, p.Size})
		size += p.Size
	}
	return out, size, nil
}

// ended closes an upload that was completed, and removes the parts that its list does not name. What it cannot remove is no harm: it
// goes with the object.
func (w *AreaWriter) ended(ctx context.Context, id string, list []listedPart) {
	ctx = context.WithoutCancel(ctx)
	at, _ := w.place(openDir + id)
	// Proof: the object names the upload, so nobody needs the sign that it is open. The parts below are in no list.
	if w.store().Delete(ctx, at) != nil || list == nil {
		return
	}
	all, err := w.parts(ctx, id)
	if err != nil {
		return
	}
	kept := make(map[string]bool, len(list))
	for _, p := range list {
		kept[p.Name] = true
	}
	all = slices.DeleteFunc(all, func(p Part) bool { return kept[p.name] })
	_ = atOnce(len(all), func(i int) error {
		at, _ := w.place(partsDir + id + "/" + all[i].name)
		return w.store().Delete(ctx, at)
	})
}

// Abort ends an upload and removes its parts.
func (w *AreaWriter) Abort(ctx context.Context, key, id string) error {
	k, n, err := w.named(ctx)
	if err != nil {
		return err
	}
	defer clear(k)
	name, err := n.object(key)
	if err != nil {
		return err
	}
	if _, err := w.opened(ctx, k, key, id); err != nil {
		return err
	}
	release, err := w.alone(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	at, full := w.at(name)
	o := &Opened{a: &w.Area, key: k, at: at, full: full}
	switch err := o.look(ctx); {
	case errs.Is(err, "not_found"):
	case err != nil:
		return err // the parts may belong to the object
	case o.Head.Parts != nil && o.Head.Parts.Upload == id:
		w.ended(ctx, id, nil)
		return ErrNoUpload
	}
	at, _ = w.place(openDir + id)
	// Proof: the caller may write the area and names the upload, and no object names it. The sign goes first, so that a part that
	// comes now sees that the upload ended.
	if err := w.store().Delete(ctx, at); err != nil {
		return err
	}
	return w.drop(ctx, id)
}

// composed gives the object under a name if it came in parts. One that cannot be read counts as none: what it leaves behind is found
// by its age.
func (w *AreaWriter) composed(ctx context.Context, k []byte, name string) (*Opened, bool) {
	at, full := w.at(name)
	stat, err := w.store().Stat(ctx, at)
	if err != nil {
		return nil, false
	}
	if n, err := seal.PlainSize(stat.Size); err != nil || n != pointerBytes {
		return nil, false
	}
	o := &Opened{a: &w.Area, key: k, at: at, full: full}
	if o.look(ctx) != nil || o.Head.Parts == nil {
		return nil, false
	}
	return o, true
}

// drop removes the folder of an upload.
func (w *AreaWriter) drop(ctx context.Context, id string) error {
	ctx = context.WithoutCancel(ctx)
	at, _ := w.place(partsDir + id + "/")
	var keys []string
	for o, err := range w.store().Folder(ctx, at) {
		if err != nil {
			return err
		}
		keys = append(keys, o.Key)
	}
	// Proof: whoever calls this has removed or written over the one object that named the upload, or found that none does.
	return atOnce(len(keys), func(i int) error { return w.store().Delete(ctx, keys[i]) })
}

// across reads the parts from to to, one after the other.
type across struct {
	o        *Opened
	ctx      context.Context
	parts    []listedPart
	from, to int64 // from the beginning of parts[0]
	now      io.Reader
	source   *ranged
}

// list gives the parts of an upload that was completed.
func (a *Area) list(ctx context.Context, k []byte, id string) (l partList, err error) {
	b, err := a.small(ctx, k, partsDir+id+"/"+listName)
	if err != nil {
		return l, err
	}
	if json.Unmarshal(b, &l) != nil || l.V != HeadForm {
		return l, errs.New("internal_error")
	}
	return l, nil
}

func (o *Opened) across(from, to int64) (*across, error) {
	l, err := o.a.list(o.ctx, o.key, o.Head.Parts.Upload)
	if errs.Is(err, "not_found") {
		// The object was written over just now: whoever asks again gets the new one.
		err = errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(l.Key, o.Head.Key) {
		return nil, errs.New("internal_error")
	}
	return &across{o: o, ctx: o.ctx, parts: l.Parts, from: from, to: to}, nil
}

func (c *across) Read(p []byte) (int, error) {
	for {
		if c.now != nil {
			n, err := c.now.Read(p)
			if n > 0 || err != io.EOF {
				if err == io.EOF {
					err = nil // the next read finds it again
				}
				return n, err
			}
			c.close()
		}
		if c.to <= 0 {
			return 0, io.EOF
		}
		if len(c.parts) == 0 {
			return 0, errs.New("internal_error")
		}
		one := c.parts[0]
		from, to := c.from, min(c.to, one.Size)
		c.parts, c.from, c.to = c.parts[1:], max(c.from-one.Size, 0), c.to-one.Size
		if from >= to {
			continue
		}
		at, full := c.o.a.place(partsDir + c.o.Head.Parts.Upload + "/" + one.Name)
		size := seal.Size(one.Size)
		c.source = &ranged{ctx: c.ctx, store: c.o.a.store(), key: at, size: size}
		r, err := seal.DecryptRange(c.o.key, full, c.source, size, from, to)
		if err != nil {
			return 0, err
		}
		c.now = r
	}
}

func (c *across) close() {
	if c.source != nil {
		_ = c.source.Close()
	}
	c.now, c.source = nil, nil
}
