package space

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"maps"
	"slices"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
)

// SnapshotForm is the number of a snapshot's form (forms.txt).
const SnapshotForm = 1

// snapHead is the first line of a snapshot.
type snapHead struct {
	V        int                `json:"v"`
	Head     uint64             `json:"head"`
	Writer   string             `json:"writer"`
	Template domain.TemplateRef `json:"template"`
	Done     []domain.Done      `json:"done,omitempty"`
	Files    int                `json:"files"`
}

// encodeSnapshot writes the state as JSON lines, one file a line in the order of the ids, compressed.
func encodeSnapshot(st *domain.State) ([]byte, error) {
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	e := json.NewEncoder(z)
	head := snapHead{V: SnapshotForm, Head: st.Head, Writer: st.Writer, Template: st.Template, Files: len(st.Files)}
	for _, k := range slices.Sorted(maps.Keys(st.Done)) {
		head.Done = append(head.Done, st.Done[k])
	}
	if err := e.Encode(head); err != nil {
		return nil, err
	}
	for _, id := range slices.Sorted(maps.Keys(st.Files)) {
		if err := e.Encode(st.Files[id]); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// decodeSnapshot reads the snapshot that is stored as number.
func decodeSnapshot(b []byte, number uint64) (*domain.State, error) {
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, domain.ErrBadObject
	}
	lines := bufio.NewReader(io.LimitReader(z, maxSnapshot))
	// A line without its end, or an end of the data that gzip did not check, is a cut snapshot.
	next := func() ([]byte, error) {
		l, err := lines.ReadBytes('\n')
		if err != nil {
			return nil, domain.ErrBadObject
		}
		return l, nil
	}
	first, err := next()
	if err != nil {
		return nil, err
	}
	if err := domain.CheckForm(first, SnapshotForm); err != nil {
		return nil, err
	}
	var head snapHead
	if err := domain.Strict(first, &head); err != nil {
		return nil, err
	}
	if head.Head != number {
		return nil, domain.ErrBadObject
	}
	st := domain.NewState()
	st.Head, st.Writer, st.Template = head.Head, head.Writer, head.Template
	for _, d := range head.Done {
		st.Done[d.Key] = d
	}
	for range head.Files {
		l, err := next()
		if err != nil {
			return nil, err
		}
		f := &domain.File{}
		if err := domain.Strict(l, f); err != nil {
			return nil, err
		}
		if err := st.Add(f); err != nil {
			return nil, err
		}
	}
	if _, err := lines.ReadByte(); err != io.EOF {
		return nil, domain.ErrBadObject
	}
	return st, nil
}

func (sp *Space) readSnapshot(ctx context.Context, key []byte, n uint64) (*domain.State, error) {
	b, err := sp.readObject(ctx, key, SnapName(n), maxSnapshot)
	if err != nil {
		return nil, err
	}
	return decodeSnapshot(b, n)
}

// WriteSnapshot writes the snapshot of the newest state and gives its number; 0 is a space without a commit. The
// state is read from the store and not taken from memory, because a snapshot is trusted over the log before it.
func (sp *Space) WriteSnapshot(ctx context.Context) (uint64, error) {
	key, err := sp.key(ctx)
	if err != nil {
		return 0, err
	}
	defer clear(key)
	st, err := sp.load(ctx, key)
	if err != nil || st.Head == 0 {
		return 0, err
	}
	b, err := encodeSnapshot(st)
	if err != nil {
		return 0, err
	}
	name := SnapName(st.Head)
	size := int64(len(b))
	return st.Head, sp.s.Objects.Put(ctx, sp.id.Key(name), seal.Encrypt(key, sp.id.Object(name), bytes.NewReader(b)),
		seal.Size(size))
}
