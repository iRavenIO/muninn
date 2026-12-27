package seal

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/sealer"
)

const (
	// TransitKey is the key of the key service that seals every space key.
	TransitKey = "odin-muninn-spaces"
	// KeyForm is the number of a sealed space key's form (forms.txt). The key service's value carries none: form 1
	// is 32 random bytes sealed under TransitKey with the space's prefix.
	KeyForm = 1
	maxHeld = 10_000
)

// ErrSpaceKey is a sealed space key that the key service answers but that does not open: it was changed or belongs
// to another space. It is not the key service being away, which is key_service_unavailable.
var ErrSpaceKey = errors.New("seal: the space key does not open")

var errClosed = errors.New("seal: the keys are closed")

type spaceKeyError struct{}

func (spaceKeyError) Error() string        { return ErrSpaceKey.Error() }
func (spaceKeyError) Is(target error) bool { return target == ErrSpaceKey }
func (spaceKeyError) Unwrap() error        { return errs.New("internal_error") }

// Sealer is what Keys needs of the key service.
type Sealer interface {
	Seal(ctx context.Context, key string, plaintext []byte, aad string) (string, error)
	Open(ctx context.Context, key, sealed, aad string) ([]byte, error)
}

type held struct {
	prefix, sealed string
	key            []byte
	at             time.Time
}

type opening struct {
	done chan struct{}
	err  error // set before done is closed
}

// Keys holds the opened space keys of one copy of a service. A key leaves it only as a copy, so that dropping one
// never changes a key that is in use.
type Keys struct {
	sealer Sealer
	clock  clock.Clock
	hold   func() time.Duration

	mu       sync.Mutex
	byPrefix map[string]*list.Element
	order    *list.List // of *held, the oldest in front
	pending  map[[2]string]*opening
	closed   bool
}

// NewKeys makes an empty holder. hold is muninn.keys.hold_seconds, read at each use.
func NewKeys(s Sealer, c clock.Clock, hold func() time.Duration) *Keys {
	return &Keys{sealer: s, clock: c, hold: hold, byPrefix: map[string]*list.Element{}, order: list.New(),
		pending: map[[2]string]*opening{}}
}

// Make draws a new space key and returns it sealed for the space with this prefix. The key is not held: it is the
// space's only if the header that carries it is written, and then it is opened from that header.
func (k *Keys) Make(ctx context.Context, prefix string) (string, error) {
	key := make([]byte, keySize)
	defer clear(key)
	// Read never returns an error: a system that cannot give random bytes ends the program.
	_, _ = rand.Read(key)
	return k.sealer.Seal(ctx, TransitKey, key, prefix)
}

// Open returns a copy of the space key, which the caller overwrites with clear when it is done with it. sealed is
// the value in the space's header.
func (k *Keys) Open(ctx context.Context, prefix, sealed string) ([]byte, error) {
	want := [2]string{prefix, sealed}
	for {
		k.mu.Lock()
		if k.closed {
			k.mu.Unlock()
			return nil, errClosed
		}
		k.expire()
		if e, ok := k.byPrefix[prefix]; ok {
			if h := e.Value.(*held); h.sealed == sealed {
				key := bytes.Clone(h.key)
				k.mu.Unlock()
				return key, nil
			}
		}
		o, running := k.pending[want]
		if !running {
			o = &opening{done: make(chan struct{})}
			k.pending[want] = o
			k.mu.Unlock()
			return k.ask(ctx, want, o)
		}
		k.mu.Unlock()
		select {
		case <-o.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if o.err != nil {
			return nil, o.err
		}
	}
}

// ask opens a key for every caller that waits for it, so it does not end when the first of them goes; the key
// service's client has its own time limit.
func (k *Keys) ask(ctx context.Context, want [2]string, o *opening) ([]byte, error) {
	prefix, sealed := want[0], want[1]
	key, err := k.sealer.Open(context.WithoutCancel(ctx), TransitKey, sealed, prefix)
	if errors.Is(err, sealer.ErrOpen) || (err == nil && len(key) != keySize) {
		clear(key)
		logx.Event(ctx, "muninn.space.key_unopenable", logx.ID(lastID(prefix)))
		err = spaceKeyError{}
	}

	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.pending, want)
	defer close(o.done)
	if err == nil && k.closed {
		clear(key)
		err = errClosed
	}
	if err != nil {
		o.err = err
		return nil, err
	}
	if old, ok := k.byPrefix[prefix]; ok {
		k.drop(old)
	}
	for len(k.byPrefix) >= maxHeld {
		k.drop(k.order.Front())
	}
	k.byPrefix[prefix] = k.order.PushBack(&held{prefix, sealed, key, k.clock.Now()})
	return bytes.Clone(key), nil
}

// drop overwrites a held key and forgets it. The lock is held.
func (k *Keys) drop(e *list.Element) {
	h := k.order.Remove(e).(*held)
	clear(h.key)
	delete(k.byPrefix, h.prefix)
}

// expire drops what was opened the hold time ago or longer. The lock is held.
func (k *Keys) expire() {
	now, hold := k.clock.Now(), k.hold()
	for e := k.order.Front(); e != nil && now.Sub(e.Value.(*held).at) >= hold; e = k.order.Front() {
		k.drop(e)
	}
}

// Forget overwrites the held key of the space with this prefix.
func (k *Keys) Forget(prefix string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if e, ok := k.byPrefix[prefix]; ok {
		k.drop(e)
	}
}

// Sweep drops the keys whose hold has ended.
func (k *Keys) Sweep() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.expire()
}

// Run drops keys as their hold ends, also when nobody asks, and all of them when ctx ends.
func (k *Keys) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			k.Close()
			return
		case <-t.C:
			k.Sweep()
		}
	}
}

// Close overwrites every held key. No key is opened or held after it.
func (k *Keys) Close() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.closed = true
	for e := k.order.Front(); e != nil; e = k.order.Front() {
		k.drop(e)
	}
}
