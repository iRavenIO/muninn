package sign

import (
	"bufio"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// The forms of a body, as x-amz-content-sha256 names them. Any other value is the hash of the whole body.
const (
	unsigned              = "UNSIGNED-PAYLOAD"
	chunksSigned          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	chunksSignedTrailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	chunksUnsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
)

const (
	checksum = "x-amz-checksum-"
	// mostLine bounds a line between two chunks, and mostTrailers their number at the end.
	mostLine     = 1024
	mostTrailers = 10
)

var sums = map[string]func() hash.Hash{
	"crc32":  func() hash.Hash { return crc32.NewIEEE() },
	"crc32c": func() hash.Hash { return crc32.New(crc32.MakeTable(crc32.Castagnoli)) },
	// The polynomial of NVMe, which the AWS command line uses by itself.
	"crc64nvme": func() hash.Hash { return crc64.New(crc64.MakeTable(0x9a6c9329ac4bc9b5)) },
	"sha1":      sha1.New,
	"sha256":    sha256.New,
}

// Body is the body of a put without its frame. It ends with an error, and never with io.EOF, when a signature, a check sum or the
// length is wrong: so whoever stores it must read to the end before it keeps it.
type Body struct {
	// Size is how many bytes there are, as the caller said.
	Size int64

	from   *bufio.Reader
	signed *Signed
	got    int64
	err    error
	// whole is the hash that the whole body must have, or empty.
	whole string
	all   hash.Hash
	// wanted has the check sums, by their header; a trailer fills in those that are empty.
	wanted map[string]string
	made   map[string]hash.Hash
	md5    string

	framed, chunks, trailer bool
	left                    int64
	before, chunk           string
	piece                   hash.Hash
}

// Body gives the body of a request whose signature was checked.
func (s *Signed) Body(r *http.Request) (*Body, error) {
	b := &Body{Size: r.ContentLength, from: bufio.NewReaderSize(r.Body, 64<<10), signed: s, wanted: map[string]string{}, made: map[string]hash.Hash{},
		md5: r.Header.Get("Content-Md5"), before: s.signature}
	switch form := r.Header.Get("X-Amz-Content-Sha256"); form {
	case "":
		return nil, refuse("InvalidRequest", "The header x-amz-content-sha256 is missing.")
	case unsigned:
	case chunksSigned, chunksSignedTrailer, chunksUnsignedTrailer:
		b.framed, b.chunks, b.trailer = true, form != chunksUnsignedTrailer, form != chunksSigned
		var err error
		if b.Size, err = strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64); err != nil {
			b.Size = -1
		}
	default:
		if h, err := hex.DecodeString(form); err != nil || len(h) != sha256.Size {
			return nil, refuse("InvalidArgument", "The header x-amz-content-sha256 has no value that is known.")
		}
		b.whole, b.all = strings.ToLower(form), sha256.New()
	}
	if b.Size < 0 {
		return nil, refuse("MissingContentLength", "The length of the body must be known before it comes.")
	}
	for name := range r.Header {
		if algo, ok := strings.CutPrefix(strings.ToLower(name), checksum); ok && algo != "type" && algo != "algorithm" {
			if err := b.want(algo, r.Header.Get(name)); err != nil {
				return nil, err
			}
		}
	}
	if names := r.Header.Get("X-Amz-Trailer"); names != "" {
		for name := range strings.SplitSeq(names, ",") {
			algo, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(name)), checksum)
			if !ok || !b.trailer {
				return nil, refuse("InvalidRequest", "A trailer can only hold a check sum.")
			}
			if err := b.want(algo, ""); err != nil {
				return nil, err
			}
		}
	}
	if b.md5 != "" {
		b.made["md5"] = md5.New()
	}
	return b, nil
}

func (b *Body) want(algo, value string) error {
	if sums[algo] == nil {
		return refuse("InvalidRequest", "The check sum "+algo+" is not known.")
	}
	b.wanted[algo], b.made[algo] = value, sums[algo]()
	return nil
}

// Read gives the bytes. The last of them may come before a fault is found.
func (b *Body) Read(p []byte) (int, error) {
	if b.err != nil || len(p) == 0 {
		return 0, b.err
	}
	n, err := b.read(p)
	if n > 0 {
		b.got += int64(n)
		if b.all != nil {
			b.all.Write(p[:n])
		}
		for _, m := range b.made {
			m.Write(p[:n])
		}
		if b.got > b.Size {
			n, err = 0, refuse("IncompleteBody", "The body is longer than was said.")
		}
	}
	if err == io.EOF {
		err = b.end()
	}
	b.err = err
	return n, err
}

func (b *Body) read(p []byte) (int, error) {
	if !b.framed {
		return b.from.Read(p)
	}
	if b.left == 0 {
		if err := b.next(); err != nil {
			return 0, err
		}
	}
	n, err := b.from.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	if b.piece != nil {
		b.piece.Write(p[:n])
	}
	if err == nil && b.left == 0 {
		err = b.closed()
	}
	return n, short(err)
}

func short(err error) error {
	if err == io.EOF {
		return refuse("IncompleteBody", "The body ended too early.")
	}
	return err
}

// next reads the line before a chunk. After the last one it reads the trailer and gives io.EOF.
func (b *Body) next() error {
	line, err := b.line()
	if err != nil {
		return err
	}
	length, rest, _ := strings.Cut(line, ";")
	if b.left, err = strconv.ParseInt(length, 16, 64); err != nil || b.left < 0 {
		return refuse("InvalidRequest", "The length of a chunk cannot be read.")
	}
	if b.chunks {
		b.chunk, b.piece = strings.TrimPrefix(rest, "chunk-signature="), sha256.New()
	}
	if b.left > 0 {
		return nil
	}
	if b.chunks {
		if err := b.verify(); err != nil {
			return err
		}
	}
	return b.trailers()
}

// closed reads the end of the line behind a chunk, and checks the signature of the chunk.
func (b *Body) closed() error {
	if line, err := b.line(); err != nil || line != "" {
		if err == nil {
			err = refuse("InvalidRequest", "A chunk is longer than was said.")
		}
		return err
	}
	if b.chunks {
		return b.verify()
	}
	return nil
}

func (b *Body) verify() error {
	return b.follows(b.signed.seal(b.signed.key, algorithm+"-PAYLOAD", b.before, hashOf(""), hex.EncodeToString(b.piece.Sum(nil))), b.chunk)
}

// follows compares a signature within the body, which the next one is made from. Behind a bearer token the client signed with a key
// that nobody knows here, so only the lengths and the check sums hold.
func (b *Body) follows(want, given string) error {
	if !b.signed.bearer && want != given {
		return refuse("SignatureDoesNotMatch", "The signature of a part of the body is wrong.")
	}
	b.before = want
	return nil
}

func (b *Body) trailers() error {
	var signed strings.Builder
	var signature string
	for range mostTrailers {
		line, err := b.line()
		if err != nil {
			// Without a trailer some callers leave out the empty line at the end.
			if e, ok := err.(*Error); !ok || e.Code != "IncompleteBody" || b.trailer {
				return err
			}
			return io.EOF
		}
		if line == "" && b.trailer && b.chunks && signature == "" {
			continue // some callers put an empty line before the signature
		}
		if line == "" {
			if b.trailer && b.chunks {
				if err := b.follows(b.signed.seal(b.signed.key, algorithm+"-TRAILER", b.before, hashOf(signed.String())), signature); err != nil {
					return err
				}
			}
			return io.EOF
		}
		name, value, _ := strings.Cut(line, ":")
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
		if name == "x-amz-trailer-signature" {
			signature = value
			continue
		}
		signed.WriteString(name + ":" + value + "\n")
		algo, ok := strings.CutPrefix(name, checksum)
		if _, named := b.wanted[algo]; !ok || !named {
			return refuse("InvalidRequest", "The trailer "+name+" was not announced.")
		}
		b.wanted[algo] = value
	}
	return refuse("InvalidRequest", "The body has too many trailers.")
}

func (b *Body) line() (string, error) {
	var line []byte
	for {
		c, err := b.from.ReadByte()
		if err != nil {
			return "", short(err)
		}
		if c == '\n' {
			return strings.TrimSuffix(string(line), "\r"), nil
		}
		if line = append(line, c); len(line) > mostLine {
			return "", refuse("InvalidRequest", "A line between two chunks is too long.")
		}
	}
}

// end checks what the whole body must be, and gives io.EOF when all of it is right.
func (b *Body) end() error {
	if b.got != b.Size {
		return refuse("IncompleteBody", "The body is shorter than was said.")
	}
	if b.all != nil && hex.EncodeToString(b.all.Sum(nil)) != b.whole {
		return refuse("XAmzContentSHA256Mismatch", "The body has another hash than x-amz-content-sha256 says.")
	}
	if b.md5 != "" && base64.StdEncoding.EncodeToString(b.made["md5"].Sum(nil)) != b.md5 {
		return refuse("BadDigest", "The body has another MD5 than Content-MD5 says.")
	}
	for algo, want := range b.wanted {
		if base64.StdEncoding.EncodeToString(b.made[algo].Sum(nil)) != want {
			return refuse("BadDigest", "The body has another check sum than "+checksum+algo+" says.")
		}
	}
	return io.EOF
}

// Sums gives the check sums that the body was found to have, by the names of their headers. It is for a body that was read.
func (b *Body) Sums() map[string]string {
	out := map[string]string{}
	for algo, v := range b.wanted {
		out[checksum+algo] = v
	}
	return out
}

// Framed tells whether a value of Content-Encoding only says that the body comes in chunks.
func Framed(encoding string) bool {
	return strings.EqualFold(strings.TrimSpace(encoding), "aws-chunked")
}

// Encoding is the encoding of the object itself: that of the request without the frame of its body.
func Encoding(header string) string {
	parts := slices.DeleteFunc(strings.Split(header, ","), Framed)
	return strings.TrimSpace(strings.Join(parts, ","))
}
