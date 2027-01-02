// Package areatest is for tests only: an object store in memory that also does what the area of a space needs.
package areatest

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"iter"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/errs"
)

// Store keeps objects in memory.
type Store struct {
	// Now gives the time of a put.
	Now func() time.Time
	// Before is called before each operation with its name and key, and its error is the answer.
	Before func(op, key string) error

	mu  sync.Mutex
	has map[string]kept
}

type kept struct {
	b []byte
	o blob.Object
}

func (s *Store) met(op, key string) error {
	if s.Before != nil {
		return s.Before(op, key)
	}
	return nil
}

func (s *Store) write(op, key string, r io.Reader, size int64, absent bool) (string, bool, error) {
	if err := s.met(op, key); err != nil {
		return "", false, err
	}
	b, err := io.ReadAll(r)
	if err == nil && int64(len(b)) != size {
		err = errors.New("another size than was said")
	}
	if err != nil {
		// As the real one does, it says nothing of the words of the reader.
		return "", false, errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	sum := md5.Sum(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, there := s.has[key]; there && absent {
		return "", false, nil
	}
	if s.has == nil {
		s.has = map[string]kept{}
	}
	o := blob.Object{Key: key, Size: size, ETag: hex.EncodeToString(sum[:])}
	if s.Now != nil {
		o.Modified = s.Now()
	}
	s.has[key] = kept{b, o}
	return o.ETag, true, nil
}

// PutTold writes an object.
func (s *Store) PutTold(_ context.Context, key string, r io.Reader, size int64) (string, error) {
	tag, _, err := s.write("put", key, r, size, false)
	return tag, err
}

// PutIfAbsentTold writes an object if there is none.
func (s *Store) PutIfAbsentTold(_ context.Context, key string, r io.Reader, size int64) (string, bool, error) {
	return s.write("put", key, r, size, true)
}

// Put is PutTold without the ETag.
func (s *Store) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	_, err := s.PutTold(ctx, key, r, size)
	return err
}

// PutIfAbsent is PutIfAbsentTold without the ETag.
func (s *Store) PutIfAbsent(ctx context.Context, key string, r io.Reader, size int64) (bool, error) {
	_, put, err := s.PutIfAbsentTold(ctx, key, r, size)
	return put, err
}

func (s *Store) one(op, key string) (kept, error) {
	if err := s.met(op, key); err != nil {
		return kept{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k, there := s.has[key]
	if !there {
		return k, errs.New("not_found")
	}
	return k, nil
}

// Stat tells of an object.
func (s *Store) Stat(_ context.Context, key string) (blob.Object, error) {
	k, err := s.one("stat", key)
	return k.o, err
}

// Get opens an object.
func (s *Store) Get(_ context.Context, key string) (io.ReadCloser, error) {
	k, err := s.one("get", key)
	return io.NopCloser(bytes.NewReader(k.b)), err
}

// GetRange opens a part of an object.
func (s *Store) GetRange(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	k, err := s.one("get", key)
	if err != nil {
		return nil, err
	}
	end := min(offset+length, int64(len(k.b)))
	return io.NopCloser(bytes.NewReader(k.b[min(offset, end):end])), nil
}

// Delete removes an object.
func (s *Store) Delete(_ context.Context, key string) error {
	if err := s.met("delete", key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.has, key)
	return nil
}

// Keys gives the keys that begin with prefix, in order.
func (s *Store) Keys(prefix string) (out []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.has {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// List gives up to 1,000 objects.
func (s *Store) List(_ context.Context, prefix, after string) (out []blob.Object, err error) {
	if err := s.met("list", prefix); err != nil {
		return nil, err
	}
	for _, k := range s.Keys(prefix) {
		if k > after && len(out) < 1000 {
			if got, err := s.one("", k); err == nil {
				out = append(out, got.o)
			}
		}
	}
	return out, nil
}

// Folder gives what lies right below a folder.
func (s *Store) Folder(_ context.Context, prefix string) iter.Seq2[blob.Object, error] {
	return func(yield func(blob.Object, error) bool) {
		if err := s.met("list", prefix); err != nil {
			yield(blob.Object{}, err)
			return
		}
		last := ""
		for _, k := range s.Keys(prefix) {
			part, _, deeper := strings.Cut(k[len(prefix):], "/")
			if deeper {
				if folder := prefix + part + "/"; folder != last {
					if last = folder; !yield(blob.Object{Key: folder, Size: -1}, nil) {
						return
					}
				}
				continue
			}
			if got, err := s.one("", k); err == nil && !yield(got.o, nil) {
				return
			}
		}
	}
}
