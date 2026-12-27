package space

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

const maxHeader = 64 << 10

// HeaderForm is the number of the header's form (forms.txt).
const HeaderForm = 1

// Header is the object `space`: plain JSON, and the only place of the space's sealed key. Removing it makes the
// rest of the space unreadable.
type Header struct {
	V         int    `json:"v"`
	Kind      string `json:"kind"`
	Owner     string `json:"owner"`
	MadeAt    string `json:"made_at"`
	KeySealed string `json:"key_sealed"`
	// Template is a hint of the template the space has reached; the truth is in the commits.
	Template        *Template       `json:"template"`
	MigrationFailed json.RawMessage `json:"migration_failed"`
}

// Template names a version of a template.
type Template struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
}

// ErrHeader is a header that is there and is not one of this space.
var ErrHeader = errors.New("space: the header does not read")

type headerError struct{}

func (headerError) Error() string        { return ErrHeader.Error() }
func (headerError) Is(target error) bool { return target == ErrHeader }
func (headerError) Unwrap() error        { return errs.New("internal_error") }

// ErrNotOpened is a space that has something and no header: its key is lost, and it is not made anew over what is there.
var ErrNotOpened = errors.New("space: there are objects and no header")

type notOpened struct{}

func (notOpened) Error() string        { return ErrNotOpened.Error() }
func (notOpened) Is(target error) bool { return target == ErrNotOpened }
func (notOpened) Unwrap() error        { return errs.New("space_not_opened") }

// Objects is what making a space needs of the object store.
type Objects interface {
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	PutIfAbsent(ctx context.Context, key string, r io.Reader, size int64) (bool, error)
	List(ctx context.Context, prefix, after string) ([]blob.Object, error)
}

// Creator makes spaces.
type Creator struct {
	Objects Objects
	Keys    *seal.Keys
	Clock   clock.Clock
	// Conditional is the setting odin.resource.object_store.conditional_writes.
	Conditional func() bool
	// Lock is needed when Conditional is false.
	Lock Lock
}

// ReadHeader reads a space's header. A space that is not there is not_found.
func ReadHeader(ctx context.Context, objects Objects, id ID) (Header, error) {
	o, err := objects.Get(ctx, id.Key(HeaderName))
	if err != nil {
		return Header{}, err
	}
	defer func() { _ = o.Close() }()
	b, err := io.ReadAll(io.LimitReader(o, maxHeader+1))
	if err != nil {
		return Header{}, errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	var h Header
	if len(b) > maxHeader || json.Unmarshal(b, &h) != nil || h.V != 1 || h.Kind != id.kind || h.Owner != id.owner ||
		h.KeySealed == "" {
		logx.Event(ctx, "muninn.object.corrupt", logx.ID(id.owner))
		return Header{}, headerError{}
	}
	return h, nil
}

// Create is CreateFrom without a template.
func (c *Creator) Create(ctx context.Context, id ID) (Header, error) {
	return c.CreateFrom(ctx, id, nil)
}

// CreateFrom gives the header of a space, and makes the space first if there is none. Of writers that do this at once
// one makes the header and all of them get that one: a key is used only when it was read from the header. A new header
// names the version of the template that the space is to start from; the space is not whole before it has it (Whole).
func (c *Creator) CreateFrom(ctx context.Context, id ID, from *Template) (Header, error) {
	h, err := ReadHeader(ctx, c.Objects, id)
	if !errs.Is(err, "not_found") {
		return h, err
	}
	release, keep := func() {}, func() {}
	if !c.Conditional() {
		// Such a store would take the second header over the first, and what was written with the first key would
		// be lost. So the look and the write happen under the lock, or not at all.
		if c.Lock == nil {
			return Header{}, errors.New("space: the object store needs a lock to make a space")
		}
		held, err := c.Lock(ctx, id.owner)
		if err != nil {
			return Header{}, err
		}
		release = held.Release
		defer func() { release() }()
		// What follows ends before the lock does.
		ctx = held
		if h, err = ReadHeader(ctx, c.Objects, id); !errs.Is(err, "not_found") {
			return h, err
		}
		keep = held.Keep
	}
	// A header is written before anything else. So what is there without one is a space that lost its key, unless
	// another writer made the space after the look: then the header is there now.
	there, err := c.Objects.List(ctx, id.Key(""), "")
	if err != nil {
		return Header{}, err
	}
	if len(there) > 0 {
		if h, err = ReadHeader(ctx, c.Objects, id); errs.Is(err, "not_found") {
			return Header{}, notOpened{}
		}
		return h, err
	}
	sealed, err := c.Keys.Make(ctx, id.Prefix())
	if err != nil {
		return Header{}, err
	}
	b, err := json.Marshal(Header{V: HeaderForm, Kind: id.kind, Owner: id.owner,
		MadeAt: c.Clock.Now().UTC().Format("2006-01-02T15:04:05.000Z"), KeySealed: sealed, Template: unreached(from)})
	if err != nil {
		return Header{}, err
	}
	_, writeErr := c.Objects.PutIfAbsent(ctx, id.Key(HeaderName), bytes.NewReader(b), int64(len(b)))
	if writeErr != nil {
		// The write may still arrive: nobody else gets the lock before it ends by itself.
		release = keep
	}
	// What is there counts, whoever wrote it, also when the store's answer to the write was lost.
	h, err = ReadHeader(ctx, c.Objects, id)
	if errs.Is(err, "not_found") && writeErr != nil {
		return Header{}, writeErr
	}
	return h, err
}

// unreached is the hint of a space that has no commit yet: the template it is begun with, and no version of it.
func unreached(from *Template) *Template {
	if from == nil {
		return nil
	}
	return &Template{ID: from.ID}
}

// WriteHint writes what the header says about the template: to is the template and the version that the commits have
// reached, nil for none, and failed the version after that could not be run. The header holds the space's key, so it
// is read again here and written back with that key and nothing else of it changed.
func (c *Creator) WriteHint(ctx context.Context, id ID, to *Template, failed json.RawMessage) error {
	h, err := ReadHeader(ctx, c.Objects, id)
	if err != nil {
		return err
	}
	h.Template, h.MigrationFailed = to, failed
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return c.Objects.Put(ctx, id.Key(HeaderName), bytes.NewReader(b), int64(len(b)))
}
