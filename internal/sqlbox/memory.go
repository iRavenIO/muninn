package sqlbox

import (
	"bytes"
	"errors"
	"io"
	"sync"
)

// pieceSize is how a file in memory grows: a piece at a time, so that nothing is copied to make room.
const pieceSize = 64 << 10

// spares are the empty pieces of the process that no connection has. They are taken again before new ones are made,
// so that what the garbage collector has yet to find stays small beside what the connections may take. When the last
// piece in use comes back, only idle of them are kept.
type spares struct {
	mu   sync.Mutex
	free [][]byte
	out  int
	// most is how many spare pieces are kept at any time; 0 is no bound while a piece is in use.
	most int
}

const idle = 128 << 20 / pieceSize

var pieces spares

func (s *spares) take() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out++
	if n := len(s.free); n > 0 {
		p := s.free[n-1]
		s.free[n-1] = nil
		s.free = s.free[:n-1]
		return p
	}
	return make([]byte, pieceSize)
}

func (s *spares) back(p [][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out -= len(p)
	s.free = append(s.free, p...)
	keep := len(s.free)
	if s.out == 0 {
		keep = min(keep, idle)
	}
	if s.most > 0 {
		keep = min(keep, s.most)
	}
	if keep < len(s.free) {
		// Copied: the old list would hold the pieces that go.
		s.free = append([][]byte(nil), s.free[:keep]...)
	}
}

// KeepSpare has the process keep at most this many bytes of empty pieces, also while others are in use. It is for a
// container, and called before the first file is read.
func KeepSpare(bytes int64) {
	pieces.mu.Lock()
	defer pieces.mu.Unlock()
	pieces.most = int(bytes / pieceSize)
}

// InUse is how many bytes the files of the process hold in this moment: 0 when every file and connection is closed.
func InUse() int64 {
	pieces.mu.Lock()
	defer pieces.mu.Unlock()
	return int64(pieces.out) * pieceSize
}

// Spare is how many bytes of empty pieces the process keeps.
func Spare() int64 {
	pieces.mu.Lock()
	defer pieces.mu.Unlock()
	return int64(len(pieces.free)) * pieceSize
}

var errFull = errors.New("sqlbox: no room")

// room is the memory that the files of one connection share: the table file, its journal, and what a sort or a big
// query puts aside. What a file gives back is used again by the next.
type room struct {
	most, used int64
	spare      [][]byte
}

// piece gives an empty piece, or nil when the room is used up.
func (r *room) piece() []byte {
	if n := len(r.spare); n > 0 {
		p := r.spare[n-1]
		r.spare = r.spare[:n-1]
		return p
	}
	if r.used+pieceSize > r.most {
		return nil
	}
	r.used += pieceSize
	return pieces.take()
}

func (r *room) back(p []byte) {
	clear(p)
	r.spare = append(r.spare, p)
}

// end gives the empty pieces to the next connection.
func (r *room) end() {
	pieces.back(r.spare)
	r.used -= int64(len(r.spare)) * pieceSize
	r.spare = nil
}

// file is a file in memory. most is the longest it may be, 0 for as long as the room lets it; full says that a
// write would have passed it.
type file struct {
	room   *room
	pieces [][]byte
	size   int64
	most   int64
	full   bool
}

func (f *file) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) && off < f.size {
		from := f.pieces[off/pieceSize][off%pieceSize:]
		if left := f.size - off; int64(len(from)) > left {
			from = from[:left]
		}
		c := copy(p[n:], from)
		n, off = n+c, off+int64(c)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *file) WriteAt(p []byte, off int64) (int, error) {
	if err := f.grow(off + int64(len(p))); err != nil {
		return 0, err
	}
	for n := 0; n < len(p); {
		c := copy(f.pieces[off/pieceSize][off%pieceSize:], p[n:])
		n, off = n+c, off+int64(c)
	}
	return len(p), nil
}

// grow makes the file at least size long. What is new is zero.
func (f *file) grow(size int64) error {
	if size <= f.size {
		return nil
	}
	if f.most > 0 && size > f.most {
		f.full = true
		return errFull
	}
	for int64(len(f.pieces))*pieceSize < size {
		p := f.room.piece()
		if p == nil {
			return errFull
		}
		f.pieces = append(f.pieces, p)
	}
	f.size = size
	return nil
}

func (f *file) Truncate(size int64) error {
	if size > f.size {
		return f.grow(size)
	}
	keep := int((size + pieceSize - 1) / pieceSize)
	for _, p := range f.pieces[keep:] {
		f.room.back(p)
	}
	clear(f.pieces[keep:])
	f.pieces = f.pieces[:keep]
	if in := size % pieceSize; in > 0 {
		clear(f.pieces[keep-1][in:])
	}
	f.size = size
	return nil
}

// File is a table file in clear text. It lies in memory only, and Close overwrites it.
type File struct{ file }

// New gives an empty file, for a table that is made.
func New() *File { return &File{file{room: &room{}}} }

// Load reads a table file of size bytes. A file that is not one of SQLite is refused.
func Load(r io.Reader, size int64) (*File, error) {
	f := New()
	f.room.most = (size + pieceSize) / pieceSize * pieceSize
	for f.size < size {
		p := f.room.piece()
		n, err := io.ReadFull(r, p[:min(pieceSize, size-f.size)])
		f.pieces, f.size = append(f.pieces, p), f.size+int64(n)
		if err != nil {
			f.Close()
			return nil, err
		}
	}
	// To the end, where a body tells whether it was whole.
	if n, err := io.Copy(io.Discard, r); err != nil || n > 0 {
		f.Close()
		return nil, errors.Join(err, io.ErrUnexpectedEOF)
	}
	if !f.valid() {
		f.Close()
		return nil, refused(Damaged)
	}
	return f, nil
}

var magic = []byte("SQLite format 3\x00")

// valid looks at the first bytes. A file that was used with a write-ahead log says so there; the log is no part of
// it, and without the mark SQLite reads it like any other.
func (f *File) valid() bool {
	if f.size < 512 || !bytes.HasPrefix(f.pieces[0], magic) {
		return false
	}
	for i := 18; i <= 19; i++ {
		if f.pieces[0][i] == 2 {
			f.pieces[0][i] = 1
		}
	}
	return true
}

// Size is the length in bytes.
func (f *File) Size() int64 { return f.size }

// Reader reads the file from its start. No connection may have it open.
func (f *File) Reader() io.Reader { return io.NewSectionReader(&f.file, 0, f.size) }

// Close overwrites the file.
func (f *File) Close() {
	_ = f.Truncate(0)
	f.room.end()
}
