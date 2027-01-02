package app

import (
	"context"
	"io"
	"iter"
	"sync"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/settings"
)

const objectStore = "odin.resource.object_store."

// objects is the object store that the settings name now. It is opened at the first use and again after a change.
type objects struct {
	settings *settings.Set
	tenant   string
	// bounded holds the connections to a fixed number, with buffers of a fixed size.
	bounded bool

	mu    sync.Mutex
	from  [6]string
	store *blob.Store
}

func (o *objects) open(ctx context.Context) (*blob.Store, error) {
	unavailable := func() error {
		logx.Event(ctx, "muninn.object_store.not_opened", logx.ErrorKind("settings"))
		return errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	secret, err := o.settings.Secret(ctx, objectStore+"secret_key")
	if err != nil {
		return nil, unavailable()
	}
	defer clear(secret)
	text := func(name string) string { return o.settings.Text(objectStore + name) }
	pathStyle := o.settings.Bool(objectStore + "path_style")
	cfg := blob.Config{Endpoint: text("endpoint"), Region: text("region"), Bucket: text("bucket"),
		AccessKey: text("access_key"), SecretKey: string(secret), Tenant: o.tenant, Product: product, VirtualHost: !pathStyle}
	from := [6]string{cfg.Endpoint, cfg.Region, cfg.Bucket, cfg.AccessKey, cfg.SecretKey}
	if !pathStyle {
		from[5] = "virtual host"
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.store == nil || o.from != from {
		if o.bounded {
			// Each client has its own places: idle connections of the one before would hold them.
			cfg.Dial = boundedDial()
		}
		s, err := blob.Open(cfg)
		if err != nil {
			return nil, unavailable()
		}
		o.store, o.from = s, from
	}
	return o.store, nil
}

func (o *objects) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	s, err := o.open(ctx)
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, key)
}

func (o *objects) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s, err := o.open(ctx)
	if err != nil {
		return nil, err
	}
	return s.GetRange(ctx, key, offset, length)
}

func (o *objects) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	s, err := o.open(ctx)
	if err != nil {
		return err
	}
	return s.Put(ctx, key, r, size)
}

func (o *objects) PutIfAbsent(ctx context.Context, key string, r io.Reader, size int64) (bool, error) {
	s, err := o.open(ctx)
	if err != nil {
		return false, err
	}
	return s.PutIfAbsent(ctx, key, r, size)
}

func (o *objects) Delete(ctx context.Context, key string) error {
	s, err := o.open(ctx)
	if err != nil {
		return err
	}
	return s.Delete(ctx, key)
}

func (o *objects) List(ctx context.Context, prefix, after string) ([]blob.Object, error) {
	s, err := o.open(ctx)
	if err != nil {
		return nil, err
	}
	return s.List(ctx, prefix, after)
}

func (o *objects) PutTold(ctx context.Context, key string, r io.Reader, size int64) (string, error) {
	s, err := o.open(ctx)
	if err != nil {
		return "", err
	}
	return s.PutTold(ctx, key, r, size)
}

func (o *objects) PutIfAbsentTold(ctx context.Context, key string, r io.Reader, size int64) (string, bool, error) {
	s, err := o.open(ctx)
	if err != nil {
		return "", false, err
	}
	return s.PutIfAbsentTold(ctx, key, r, size)
}

func (o *objects) Stat(ctx context.Context, key string) (blob.Object, error) {
	s, err := o.open(ctx)
	if err != nil {
		return blob.Object{}, err
	}
	return s.Stat(ctx, key)
}

func (o *objects) Folder(ctx context.Context, prefix string) iter.Seq2[blob.Object, error] {
	s, err := o.open(ctx)
	if err != nil {
		return func(yield func(blob.Object, error) bool) { yield(blob.Object{}, err) }
	}
	return s.Folder(ctx, prefix)
}
