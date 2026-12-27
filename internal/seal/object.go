// Package seal makes and reads the encrypted objects of a space and holds the space keys. It touches no disk.
package seal

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"strings"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
)

const (
	// ObjectForm is the number of an encrypted object's form (forms.txt); the first bytes of every object carry it.
	ObjectForm = 1
	magic      = "ODM" + string(rune('0'+ObjectForm))
	saltSize   = 16
	headerSize = len(magic) + saltSize
	// pieceSize is the length of a plaintext piece; only the last one of an object may be shorter.
	pieceSize   = 1 << 20
	tagSize     = 16
	sealedPiece = pieceSize + tagSize
	keySize     = 32
	keyInfo     = "odin-muninn-object-v1\x00"
)

var (
	// ErrCorrupt is an object that does not open: changed, cut, lengthened, moved or read with another key.
	ErrCorrupt = errors.New("seal: the object is corrupt")
	// ErrSource is a failure of what the object or the plaintext is read from. It says nothing about the object.
	ErrSource = errors.New("seal: the source failed")
	// ErrRange is a range that does not lie inside the file.
	ErrRange = errors.New("seal: the range is outside the file")
)

// corruptError holds the object's name and nothing else of it.
type corruptError struct{ name string }

func (e *corruptError) Error() string        { return ErrCorrupt.Error() + ": " + e.name }
func (e *corruptError) Is(target error) bool { return target == ErrCorrupt }
func (e *corruptError) Unwrap() error        { return errs.New("internal_error") }

// sourceError keeps the cause for errors.Is and leaves its words out.
type sourceError struct{ cause error }

func (e *sourceError) Error() string        { return ErrSource.Error() }
func (e *sourceError) Is(target error) bool { return target == ErrSource }
func (e *sourceError) Unwrap() error        { return e.cause }

type rangeError struct{}

func (rangeError) Error() string        { return ErrRange.Error() }
func (rangeError) Is(target error) bool { return target == ErrRange }
func (rangeError) Unwrap() error        { return errs.New("invalid_request") }

// lastID is the id in a name that says most about what is meant: the file of a version, else the space.
func lastID(name string) string {
	parts := strings.Split(name, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if ids.Prefix(parts[i]) != "" {
			return parts[i]
		}
	}
	return ""
}

// corrupt tells the log and the caller that an object does not open. The log takes ids only.
func corrupt(name string) error {
	logx.Event(context.Background(), "muninn.object.corrupt", logx.ID(lastID(name)))
	return &corruptError{name}
}

// objectKey derives the key of one write of one object. A zero byte ends the constant, and a name holds none, so
// no two names give the same input. The caller overwrites the key.
func objectKey(spaceKey, salt []byte, name string) ([]byte, error) {
	if len(spaceKey) != keySize {
		return nil, errors.New("seal: a space key has 32 bytes")
	}
	if name == "" || strings.ContainsRune(name, 0) {
		return nil, errors.New("seal: not the name of an object")
	}
	return hkdf.Key(sha256.New, spaceKey, salt, keyInfo+name, keySize)
}

// pieces seals or opens the pieces of one write of one object.
type pieces struct {
	gcm    cipher.AEAD
	prefix string // the part of the associated data that every piece shares
}

func newPieces(spaceKey, salt []byte, name string) (*pieces, error) {
	key, err := objectKey(spaceKey, salt, name)
	if err != nil {
		return nil, err
	}
	// The cipher keeps its own schedule of the key, which Go gives no way to overwrite.
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("seal: the cipher cannot be made")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("seal: the cipher cannot be made")
	}
	return &pieces{gcm, name + "\x00"}, nil
}

// place is the nonce and the associated data of piece number i. The nonce repeats only under another key, since a
// key serves one write and a write numbers its pieces once.
func (p *pieces) place(i uint64, last bool) (nonce, aad []byte) {
	nonce = binary.BigEndian.AppendUint64(make([]byte, 4, 12), i)
	aad = binary.BigEndian.AppendUint64([]byte(p.prefix), i)
	mark := byte(0)
	if last {
		mark = 1
	}
	return nonce, append(aad, mark)
}

// fill reads until b is full or the source ends. Only the source's own io.EOF is an end: any other error, also one
// that wraps it or says a stream was cut, is a failure and never the end of a shorter object.
func fill(src io.Reader, b []byte) (n int, end bool, err error) {
	for n < len(b) {
		m, err := src.Read(b[n:])
		n += m
		if err == io.EOF {
			return n, true, nil
		}
		if err != nil {
			return n, false, &sourceError{err}
		}
	}
	return n, false, nil
}

// chunks cuts a source into chunks of one size and knows which is the last, by reading one byte ahead.
type chunks struct {
	src   io.Reader
	buf   []byte // size bytes and the one ahead; its capacity has room for a tag
	ahead byte
	have  bool
}

func newChunks(src io.Reader, size int) *chunks {
	return &chunks{src: src, buf: make([]byte, size+1, size+tagSize)}
}

func (c *chunks) read() (chunk []byte, last bool, err error) {
	size, n := len(c.buf)-1, 0
	if c.have {
		c.buf[0], n = c.ahead, 1
	}
	m, end, err := fill(c.src, c.buf[n:])
	if err != nil {
		return nil, false, err
	}
	n += m
	if !end {
		c.ahead, c.have = c.buf[size], true
		return c.buf[:size], false, nil
	}
	// The source can end with the very byte that was read ahead.
	if n > size {
		c.ahead, c.have, c.src = c.buf[size], true, strings.NewReader("")
		return c.buf[:size], false, nil
	}
	return c.buf[:n], true, nil
}

// stream gives out what next makes, one part after the other. An error stays.
type stream struct {
	next func() ([]byte, error) // a part, and io.EOF with the last one
	out  []byte
	err  error
}

func (s *stream) Read(p []byte) (int, error) {
	for len(s.out) == 0 && s.err == nil {
		s.out, s.err = s.next()
	}
	if len(s.out) == 0 {
		return 0, s.err
	}
	n := copy(p, s.out)
	s.out = s.out[n:]
	return n, nil
}

func failed(err error) *stream { return &stream{err: err} }

// Encrypt gives the object that holds what r gives, under this name. The space key is not kept: the caller may
// overwrite it when Encrypt returns.
func Encrypt(spaceKey []byte, name string, r io.Reader) io.Reader {
	return encrypt(spaceKey, name, r, rand.Reader)
}

// encrypt takes the source of the salt, so that a test can fix it.
func encrypt(spaceKey []byte, name string, r, random io.Reader) io.Reader {
	header := make([]byte, headerSize)
	copy(header, magic)
	if _, err := io.ReadFull(random, header[len(magic):]); err != nil {
		return failed(errors.New("seal: no salt can be drawn"))
	}
	p, err := newPieces(spaceKey, header[len(magic):], name)
	if err != nil {
		return failed(err)
	}
	c := newChunks(r, pieceSize)
	var number uint64
	begun := false
	return &stream{next: func() ([]byte, error) {
		if !begun {
			begun = true
			return header, nil
		}
		plain, last, err := c.read()
		if err != nil {
			return nil, err
		}
		nonce, aad := p.place(number, last)
		number++
		// In place: the plaintext is overwritten by what is sealed.
		out := p.gcm.Seal(plain[:0], nonce, plain, aad)
		if last {
			return out, io.EOF
		}
		return out, nil
	}}
}

// open checks one piece and gives its plaintext, in place.
func (p *pieces) open(sealed []byte, i uint64, last bool) ([]byte, error) {
	// An empty file is one empty piece; after another piece there is never an empty one.
	if len(sealed) < tagSize || (i > 0 && len(sealed) == tagSize) {
		return nil, ErrCorrupt
	}
	nonce, aad := p.place(i, last)
	return p.gcm.Open(sealed[:0], nonce, sealed, aad)
}

// Decrypt gives the plaintext of the object that r gives. No byte of a piece comes out before the piece's tag is
// checked, and io.EOF comes only after the piece that carries the mark of the last one. The pieces before a fault
// have come out when it is found: a caller must not take them for the file.
func Decrypt(spaceKey []byte, name string, r io.Reader) io.Reader {
	var (
		p      *pieces
		c      *chunks
		number uint64
	)
	return &stream{next: func() ([]byte, error) {
		if p == nil {
			header := make([]byte, headerSize)
			n, _, err := fill(r, header)
			if err != nil {
				return nil, err
			}
			if n < headerSize || string(header[:len(magic)]) != magic {
				return nil, corrupt(name)
			}
			if p, err = newPieces(spaceKey, header[len(magic):], name); err != nil {
				return nil, err
			}
			c = newChunks(r, sealedPiece)
		}
		sealed, last, err := c.read()
		if err != nil {
			return nil, err
		}
		plain, err := p.open(sealed, number, last)
		if err != nil {
			return nil, corrupt(name)
		}
		number++
		if last {
			return plain, io.EOF
		}
		return plain, nil
	}}
}

// layout tells, from the size of an object, how many pieces it has and how long the last one is.
func layout(size int64) (count, last int64, err error) {
	if size < int64(headerSize+tagSize) {
		return 0, 0, ErrCorrupt
	}
	body := size - int64(headerSize)
	count = (body-1)/sealedPiece + 1
	last = body - (count-1)*sealedPiece
	if last < tagSize || (count > 1 && last == tagSize) {
		return 0, 0, ErrCorrupt
	}
	return count, last, nil
}

// Size is the length of the object that holds a file of plain bytes.
func Size(plain int64) int64 {
	return int64(headerSize) + plain + max(1, (plain+pieceSize-1)/pieceSize)*tagSize
}

// PlainSize is the length of the file that an object of this size holds. A size that no object has is ErrCorrupt.
func PlainSize(size int64) (int64, error) {
	count, _, err := layout(size)
	if err != nil {
		return 0, err
	}
	return size - int64(headerSize) - count*tagSize, nil
}

// readAt fills b from the object. An object that ends early is shorter than it was said to be.
func readAt(at io.ReaderAt, b []byte, off int64, name string) error {
	n, err := at.ReadAt(b, off)
	switch {
	case n == len(b):
		return nil
	case err == io.EOF:
		return corrupt(name)
	case err == nil:
		err = io.ErrNoProgress
	}
	return &sourceError{err}
}

// DecryptRange gives the bytes from to to (not with to) of the file in an object of size bytes, and reads only the
// pieces that hold them; for an empty range it still reads and checks one. size says which piece is the last, so
// it comes from the store, and the caller compares PlainSize(size) with the size the commit records: a range that
// does not reach the last piece does not show that an object was cut.
func DecryptRange(spaceKey []byte, name string, at io.ReaderAt, size int64, from, to int64) (io.Reader, error) {
	count, lastLength, err := layout(size)
	if err != nil {
		return nil, corrupt(name)
	}
	if plain := size - int64(headerSize) - count*tagSize; from < 0 || to < from || to > plain {
		return nil, rangeError{}
	}
	header := make([]byte, headerSize)
	if err := readAt(at, header, 0, name); err != nil {
		return nil, err
	}
	if string(header[:len(magic)]) != magic {
		return nil, corrupt(name)
	}
	p, err := newPieces(spaceKey, header[len(magic):], name)
	if err != nil {
		return nil, err
	}
	i := min(from/pieceSize, count-1)
	end := i
	if to > from {
		end = (to - 1) / pieceSize
	}
	var buf []byte
	return &stream{next: func() ([]byte, error) {
		length := int64(sealedPiece)
		if i == count-1 {
			length = lastLength
		}
		if int64(cap(buf)) < length {
			buf = make([]byte, length)
		}
		buf = buf[:length]
		if err := readAt(at, buf, int64(headerSize)+i*sealedPiece, name); err != nil {
			return nil, err
		}
		plain, err := p.open(buf, uint64(i), i == count-1)
		if err != nil {
			return nil, corrupt(name)
		}
		start := i * pieceSize
		part := plain[max(from-start, 0):min(to-start, int64(len(plain)))]
		if i == end {
			return part, io.EOF
		}
		i++
		return part, nil
	}}, nil
}
