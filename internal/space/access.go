package space

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
)

const (
	recordDir = "access/"
	maxRecord = 16 << 10
	// lastTime is the largest time a record's name can hold, in milliseconds: 13 digits.
	lastTime = 9_999_999_999_999
)

var recordName = regexp.MustCompile(`^access/[0-9]{13}-` + domain.RecordPrefix + `_[0-9a-z]+$`)

// opened tells a store that fails from an object that is wrong, as readObject does, piece by piece.
type opened struct {
	ctx   context.Context
	sp    *Space
	plain io.Reader
	from  io.Closer
	key   []byte
}

func (o *opened) Read(p []byte) (int, error) {
	n, err := o.plain.Read(p)
	switch {
	case err == nil || err == io.EOF:
		return n, err
	case errors.Is(err, seal.ErrSource):
		return n, errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	return n, o.sp.broken(o.ctx, err)
}

func (o *opened) Close() error {
	clear(o.key)
	return o.from.Close()
}

// OpenObject gives the plaintext of one object of a version. The caller closes it.
func (sp *Space) OpenObject(ctx context.Context, name string) (io.ReadCloser, error) {
	if !strings.HasPrefix(name, "v/") {
		return nil, errs.New("internal_error")
	}
	key, err := sp.key(ctx)
	if err != nil {
		return nil, err
	}
	from, err := sp.s.Objects.Get(ctx, sp.id.Key(name))
	if err != nil {
		clear(key)
		if errs.Is(err, "not_found") {
			// The state names it, so it is lost.
			return nil, sp.broken(ctx, logError{})
		}
		return nil, err
	}
	return &opened{ctx, sp, seal.Decrypt(key, sp.id.Object(name), from), from, key}, nil
}

// ranged reads one object at any place. It keeps one stream open as long as the reads go on one after the other.
type ranged struct {
	ctx   context.Context
	store interface {
		GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	}
	key        string
	size, next int64
	from       io.ReadCloser
}

func (r *ranged) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= r.size {
		return 0, io.EOF
	}
	if r.from == nil || off != r.next {
		_ = r.Close()
		// The header is asked for by itself: the pieces that are wanted mostly stand elsewhere.
		length := r.size - off
		if off == 0 {
			length = int64(len(p))
			defer func() { _ = r.Close() }()
		}
		from, err := r.store.GetRange(r.ctx, r.key, off, length)
		if err != nil {
			return 0, err
		}
		r.from, r.next = from, off
	}
	n, err := io.ReadFull(r.from, p)
	r.next += int64(n)
	if err != nil {
		_ = r.Close()
		if errors.Is(err, io.ErrUnexpectedEOF) {
			err = io.EOF
		}
	}
	return n, err
}

func (r *ranged) Close() error {
	if r.from == nil {
		return nil
	}
	err := r.from.Close()
	r.from = nil
	return err
}

// OpenRange gives the bytes from to to (not with to) of a version, from the size that its commit records. An object
// of another size is not the version, so it is refused before a byte is given.
func (sp *Space) OpenRange(ctx context.Context, v domain.Version, from, to int64) (io.ReadCloser, error) {
	if !strings.HasPrefix(v.Object, "v/") {
		return nil, errs.New("internal_error")
	}
	key, err := sp.key(ctx)
	if err != nil {
		return nil, err
	}
	r, ra, err := sp.openRange(ctx, key, v, from, to)
	if err != nil {
		clear(key)
		return nil, err
	}
	return &opened{ctx, sp, r, ra, key}, nil
}

func (sp *Space) openRange(ctx context.Context, key []byte, v domain.Version, from, to int64) (io.Reader, *ranged, error) {
	name := sp.id.Key(v.Object)
	page, err := sp.s.Objects.List(ctx, name, "")
	if err != nil {
		return nil, nil, err
	}
	// The name itself comes before every longer one that begins with it.
	if len(page) == 0 || page[0].Key != name {
		return nil, nil, sp.broken(ctx, logError{})
	}
	if plain, err := seal.PlainSize(page[0].Size); err != nil || plain != v.Size {
		return nil, nil, sp.broken(ctx, logError{})
	}
	ra := &ranged{ctx: ctx, store: sp.s.Objects, key: name, size: page[0].Size}
	r, err := seal.DecryptRange(key, sp.id.Object(v.Object), ra, page[0].Size, from, to)
	switch {
	case errors.Is(err, seal.ErrSource):
		err = errs.New("store_unavailable", map[string]any{"store": "object"})
	case errors.Is(err, seal.ErrCorrupt):
		err = sp.broken(ctx, err)
	}
	if err != nil {
		_ = ra.Close()
		return nil, nil, err
	}
	return r, ra, nil
}

// RemoveFiles removes every object of the files that the state no longer has. It is called after the commit that
// purged them, so that nothing that is named is ever removed. What it cannot remove is an orphan and goes later.
func (sp *Space) RemoveFiles(ctx context.Context, files []string) error {
	st, err := sp.State(ctx)
	if err != nil {
		return err
	}
	for _, file := range files {
		if !domain.ValidFile(file) || st.Files[file] != nil {
			continue
		}
		prefix := sp.id.Key("v/" + file + "/")
		for after := ""; ; {
			page, err := sp.s.Objects.List(ctx, prefix, after)
			if err != nil {
				return err
			}
			for _, o := range page {
				after = o.Key
				// Proof: a commit purged the file, and the state read after it does not have it.
				if err := sp.s.Objects.Delete(ctx, o.Key); err != nil {
					return err
				}
			}
			if len(page) < listPage {
				break
			}
		}
	}
	return nil
}

// PutRecord writes one access record under the space. It returns once the store has said yes. The name holds the
// time counted down, so that a listing gives the newest first.
func (sp *Space) PutRecord(ctx context.Context, at time.Time, id string, plain []byte) error {
	name := fmt.Sprintf("%s%013d-%s", recordDir, lastTime-at.UnixMilli(), id)
	if !ids.Valid(id, domain.RecordPrefix) || !recordName.MatchString(name) || len(plain) > maxRecord {
		return errs.New("internal_error")
	}
	key, err := sp.key(ctx)
	if err != nil {
		return err
	}
	defer clear(key)
	b, err := io.ReadAll(seal.Encrypt(key, sp.id.Object(name), bytes.NewReader(plain)))
	if err != nil {
		return err
	}
	return sp.s.Objects.Put(ctx, sp.id.Key(name), bytes.NewReader(b), int64(len(b)))
}

// Records gives up to limit access records after the name after, newest first, and the name to go on from, which is
// empty at the end. A record that does not read is an error: none is passed over.
func (sp *Space) Records(ctx context.Context, after string, limit int) ([][]byte, string, error) {
	if after != "" && !recordName.MatchString(after) || limit < 1 || limit >= listPage {
		return nil, "", errs.New("invalid_request", map[string]any{"field": "cursor"})
	}
	from := ""
	if after != "" {
		from = sp.id.Key(after)
	}
	page, err := sp.s.Objects.List(ctx, sp.id.Key(recordDir), from)
	if err != nil {
		return nil, "", err
	}
	key, err := sp.key(ctx)
	if err != nil {
		return nil, "", err
	}
	defer clear(key)
	var out [][]byte
	last := ""
	for _, o := range page {
		if len(out) == limit {
			return out, last, nil
		}
		last = strings.TrimPrefix(o.Key, sp.id.Key(""))
		b, err := sp.readObject(ctx, key, last, maxRecord)
		if err != nil {
			return nil, "", err
		}
		out = append(out, b)
	}
	return out, "", nil
}
