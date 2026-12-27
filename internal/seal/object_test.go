package seal

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"testing"
	"testing/iotest"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

const (
	mib = 1 << 20
	// One whole piece as it lies in an object: the bytes and the tag.
	full = mib + 16
	// The name of the vectors.
	name = "tnt_00000000000000000000000001/muninn/u/usr_00000000000000000000000002/v/fil_00000000000000000000000003/1-0a1b2c3d"
)

func testKey() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i)
	}
	return k
}

func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func sealed(t *testing.T, plain []byte) []byte {
	t.Helper()
	b, err := io.ReadAll(Encrypt(testKey(), name, bytes.NewReader(plain)))
	require.NoError(t, err)
	return b
}

// refused asserts that the object is corrupt and that exactly the bytes of want came out before that was told.
func refused(t *testing.T, key []byte, as string, object, want []byte) {
	t.Helper()
	got, err := io.ReadAll(Decrypt(key, as, bytes.NewReader(object)))
	require.ErrorIs(t, err, ErrCorrupt)
	require.NotErrorIs(t, err, ErrSource)
	require.True(t, errs.Is(err, "internal_error"))
	require.Equal(t, len(want), len(got))
	require.True(t, bytes.Equal(want, got))
}

// forge seals pieces as given, each with the mark given, straight from the primitives: what a writer that does not
// keep the rules of the format would make.
func forge(t *testing.T, pieces [][]byte, last []bool) []byte {
	t.Helper()
	salt := bytes.Repeat([]byte{7}, 16)
	key, err := hkdf.Key(sha256.New, testKey(), salt, "odin-muninn-object-v1\x00"+name, 32)
	require.NoError(t, err)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	out := append([]byte("ODM1"), salt...)
	for i, p := range pieces {
		nonce := binary.BigEndian.AppendUint64(make([]byte, 4), uint64(i))
		aad := binary.BigEndian.AppendUint64([]byte(name+"\x00"), uint64(i))
		mark := byte(0)
		if last[i] {
			mark = 1
		}
		out = gcm.Seal(out, nonce, p, append(aad, mark))
	}
	return out
}

// The bytes below were computed outside this code, from the form that the README of this package tells, with OpenSSL
// through Node: key 00..1f, salt a0..af, byte i of the plaintext is i mod 251.
type vector struct {
	size, length         int
	sha, all, head, tail string
}

func (v vector) check(t *testing.T) {
	t.Helper()
	salt, err := hex.DecodeString("a0a1a2a3a4a5a6a7a8a9aaabacadaeaf")
	require.NoError(t, err)
	got, err := io.ReadAll(encrypt(testKey(), name, bytes.NewReader(pattern(v.size)), bytes.NewReader(salt)))
	require.NoError(t, err)
	require.Len(t, got, v.length)
	sum := sha256.Sum256(got)
	require.Equal(t, v.sha, hex.EncodeToString(sum[:]))
	if v.all != "" {
		require.Equal(t, v.all, hex.EncodeToString(got))
	} else {
		require.Equal(t, v.head, hex.EncodeToString(got[:52]))
		require.Equal(t, v.tail, hex.EncodeToString(got[len(got)-40:]))
	}
	plain, err := io.ReadAll(Decrypt(testKey(), name, bytes.NewReader(got)))
	require.NoError(t, err)
	require.True(t, bytes.Equal(pattern(v.size), plain))
}

func TestVectors_empty(t *testing.T) {
	vector{size: 0, length: 36, sha: "4a205ed391e50bb81266002358d580579ef3798bdbff4ef19fdb67ae39ff61d7",
		all: "4f444d31a0a1a2a3a4a5a6a7a8a9aaabacadaeafdc2cad74235a88eb597d4866072ebfe3"}.check(t)
}

func TestVectors_oneByte(t *testing.T) {
	vector{size: 1, length: 37, sha: "12db7d9519b461302a4ac96dd9f38c466c6d3455b449f70346937a9ce6054725",
		all: "4f444d31a0a1a2a3a4a5a6a7a8a9aaabacadaeaffc8b1df6cb73c6aef8e75271a108f71c9b"}.check(t)
}

func TestVectors_onePiece(t *testing.T) {
	vector{size: mib, length: 1048612, sha: "c77e5f2666e660ce225a66ff15d233d5d30f70d22007c4e5036947a46bb6e3ce",
		head: "4f444d31a0a1a2a3a4a5a6a7a8a9aaabacadaeaffc45f62a709c9acd8f9ce450917ea70914c77028afdbc953f9559880445afb36",
		tail: "1c00f9f00f3b99466d3d954b77d950602e85d5c9645c69e685fb7165db8d18d40f83c1380983295c"}.check(t)
}

func TestVectors_onePiecePlusOne(t *testing.T) {
	vector{size: mib + 1, length: 1048629, sha: "a9efcc36f5119f9821db69a74b9dde0d87e2cb304e73508ae9179d55ac116901",
		head: "4f444d31a0a1a2a3a4a5a6a7a8a9aaabacadaeaffc45f62a709c9acd8f9ce450917ea70914c77028afdbc953f9559880445afb36",
		tail: "85d5c9645c69e6330e42d13d7e2eed8b70cc639a95ff2abc28d1510a7dac9f40073b22fe8ef79a46"}.check(t)
}

func randomTo(t *testing.T, n int) int {
	t.Helper()
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)+1))
	require.NoError(t, err)
	return int(v.Int64())
}

func TestRoundTrip_Random(t *testing.T) {
	sizes := []int{0, 1, 17, mib - 1, mib, mib + 1, 2 * mib, 5*mib - 1, 5 * mib}
	for range 4 {
		sizes = append(sizes, randomTo(t, 5*mib))
	}
	for _, size := range sizes {
		plain := make([]byte, size)
		_, err := rand.Read(plain)
		require.NoError(t, err)
		// The source gives what it likes at a time.
		object, err := io.ReadAll(Encrypt(testKey(), name, iotest.HalfReader(bytes.NewReader(plain))))
		require.NoError(t, err)
		require.Len(t, object, 20+size+16*max(1, (size+mib-1)/mib), size)
		got, err := PlainSize(int64(len(object)))
		require.NoError(t, err)
		require.Equal(t, int64(size), got)
		out, err := io.ReadAll(Decrypt(testKey(), name, iotest.HalfReader(bytes.NewReader(object))))
		require.NoError(t, err, size)
		require.True(t, bytes.Equal(plain, out), size)

		from := randomTo(t, size)
		to := from + randomTo(t, size-from)
		r, err := DecryptRange(testKey(), name, bytes.NewReader(object), int64(len(object)), int64(from), int64(to))
		require.NoError(t, err)
		part, err := io.ReadAll(iotest.OneByteReader(io.LimitReader(r, 100)))
		require.NoError(t, err)
		rest, err := io.ReadAll(r)
		require.NoError(t, err)
		require.True(t, bytes.Equal(plain[from:to], append(part, rest...)), "%d %d %d", size, from, to)
	}
}

func TestMovedPiece_Refused(t *testing.T) {
	plain := pattern(2*mib + 5)
	object := sealed(t, plain)
	head, a, b, c := object[:20], object[20:20+full], object[20+full:20+2*full], object[20+2*full:]
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	refused(t, testKey(), name, join(head, b, a, c), nil)
	refused(t, testKey(), name, join(head, a, a, c), plain[:mib])
	refused(t, testKey(), name, join(head, a, c, b), plain[:mib])
	// A piece of the same place from another write of the same name.
	other := sealed(t, plain)
	refused(t, testKey(), name, join(head, a, other[20+full:20+2*full], c), plain[:mib])
	refused(t, testKey(), name, join(other[:20], a, b, c), nil)
}

func TestDroppedLastPiece_Refused(t *testing.T) {
	plain := pattern(2*mib + 5)
	object := sealed(t, plain)
	// Cut exactly at the border of a piece: the piece that is now at the end does not carry the mark of the last.
	refused(t, testKey(), name, object[:20+2*full], plain[:mib])
	refused(t, testKey(), name, object[:20+full], nil)
	refused(t, testKey(), name, object[:20], nil)
	refused(t, testKey(), name, object[:19], nil)
	refused(t, testKey(), name, nil, nil)
	refused(t, testKey(), name, object[:len(object)-1], plain[:2*mib])
	refused(t, testKey(), name, object[:20+full+1], plain[:mib])
	// Bytes after the last piece.
	refused(t, testKey(), name, append(bytes.Clone(object), 0), plain[:2*mib])
	exact := sealed(t, plain[:mib])
	refused(t, testKey(), name, append(bytes.Clone(exact), 0), nil)
	refused(t, testKey(), name, append(bytes.Clone(exact), exact[20:]...), nil)
	// Nothing at all sealed with the key.
	refused(t, testKey(), name, append(append([]byte("ODM1"), make([]byte, 16)...), make([]byte, 16)...), nil)
}

// A source may give its last bytes together with its end, also when they are the one byte read ahead.
func TestEndGivenWithTheLastBytes(t *testing.T) {
	for _, size := range []int{0, 1, mib, mib + 1, 2 * mib} {
		object, err := io.ReadAll(Encrypt(testKey(), name, iotest.DataErrReader(bytes.NewReader(pattern(size)))))
		require.NoError(t, err)
		require.Len(t, object, 20+size+16*max(1, (size+mib-1)/mib))
		for _, src := range []io.Reader{iotest.DataErrReader(bytes.NewReader(object)), &allAtOnce{object}} {
			got, err := io.ReadAll(Decrypt(testKey(), name, src))
			require.NoError(t, err)
			require.True(t, bytes.Equal(pattern(size), got), size)
		}
		got, err := io.ReadAll(Decrypt(testKey(), name, bytes.NewReader(sealed(t, pattern(size)))))
		require.NoError(t, err)
		require.True(t, bytes.Equal(pattern(size), got), size)
		got, err = io.ReadAll(Decrypt(testKey(), name, &allAtOnce{sealed(t, pattern(size))}))
		require.NoError(t, err)
		require.True(t, bytes.Equal(pattern(size), got), size)
	}
}

// allAtOnce gives what is asked for and says that it has ended in the same call.
type allAtOnce struct{ b []byte }

func (a *allAtOnce) Read(p []byte) (int, error) {
	n := copy(p, a.b)
	a.b = a.b[n:]
	if len(a.b) == 0 {
		return n, io.EOF
	}
	return n, nil
}

// An empty file is one empty piece; after a piece there is never an empty one, also when its tag is right.
func TestEmptyPieceAfterAnother_Refused(t *testing.T) {
	object := forge(t, [][]byte{pattern(mib), nil}, []bool{false, true})
	got, err := io.ReadAll(Decrypt(testKey(), name, bytes.NewReader(object)))
	require.ErrorIs(t, err, ErrCorrupt)
	require.LessOrEqual(t, len(got), mib)
	_, err = DecryptRange(testKey(), name, bytes.NewReader(object), int64(len(object)), 0, 1)
	require.ErrorIs(t, err, ErrCorrupt)
	// The same two pieces without the empty one open.
	object = forge(t, [][]byte{pattern(mib)}, []bool{true})
	got, err = io.ReadAll(Decrypt(testKey(), name, bytes.NewReader(object)))
	require.NoError(t, err)
	require.True(t, bytes.Equal(pattern(mib), got))
}

func TestRenamedObject_Refused(t *testing.T) {
	object := sealed(t, pattern(100))
	for _, other := range []string{name + "x", name[:len(name)-1], "tnt_x/muninn/u/usr_x/space"} {
		refused(t, testKey(), other, object, nil)
	}
	key := testKey()
	key[31]++
	refused(t, key, name, object, nil)
	for _, at := range []int{0, 3, 4, 19, 20, len(object) - 1} {
		changed := bytes.Clone(object)
		changed[at] ^= 1
		refused(t, testKey(), name, changed, nil)
	}
}

func TestTwoWritesSameName_DifferentKeys(t *testing.T) {
	a, b := sealed(t, pattern(100)), sealed(t, pattern(100))
	require.NotEqual(t, a[4:20], b[4:20])
	require.NotEqual(t, a[20:], b[20:])
	ka, err := objectKey(testKey(), a[4:20], name)
	require.NoError(t, err)
	kb, err := objectKey(testKey(), b[4:20], name)
	require.NoError(t, err)
	require.NotEqual(t, ka, kb)
}

func TestSaltThatCannotBeDrawn_FailsTheWrite(t *testing.T) {
	boom := errors.New("boom")
	for _, random := range []io.Reader{iotest.ErrReader(boom), bytes.NewReader(make([]byte, 15))} {
		r := encrypt(testKey(), name, bytes.NewReader(pattern(10)), random)
		for range 2 {
			n, err := r.Read(make([]byte, 100))
			require.Error(t, err)
			require.NotErrorIs(t, err, io.EOF)
			require.Zero(t, n)
		}
	}
}

func TestSourceThatFails_IsNotACorruptObject(t *testing.T) {
	plain := pattern(2*mib + 5)
	object := sealed(t, plain)
	for _, boom := range []error{errors.New("boom"), io.ErrUnexpectedEOF, fmt.Errorf("cut: %w", io.EOF)} {
		for _, at := range []int{0, 10, 20, 20 + full, 20 + full + 9, len(object)} {
			failing := io.MultiReader(bytes.NewReader(object[:at]), iotest.ErrReader(boom))
			got, err := io.ReadAll(Decrypt(testKey(), name, failing))
			require.ErrorIs(t, err, ErrSource, "%v at %d", boom, at)
			require.ErrorIs(t, err, boom)
			require.NotErrorIs(t, err, ErrCorrupt)
			require.True(t, bytes.HasPrefix(plain, got))
			require.LessOrEqual(t, len(got), 2*mib)
		}
		// A write of a body that was cut is no write.
		failing := io.MultiReader(bytes.NewReader(plain[:mib+3]), iotest.ErrReader(boom))
		_, err := io.ReadAll(Encrypt(testKey(), name, failing))
		require.ErrorIs(t, err, ErrSource)
		require.ErrorIs(t, err, boom)
	}
}

func TestKeyOrNameOfAWrongForm_Refused(t *testing.T) {
	object := sealed(t, pattern(5))
	for _, c := range []struct {
		key  []byte
		name string
	}{{nil, name}, {testKey()[:31], name}, {append(testKey(), 0), name}, {testKey(), ""}, {testKey(), "a\x00b"}} {
		_, err := io.ReadAll(Encrypt(c.key, c.name, bytes.NewReader(nil)))
		require.Error(t, err)
		_, err = io.ReadAll(Decrypt(c.key, c.name, bytes.NewReader(object)))
		require.Error(t, err)
		_, err = DecryptRange(c.key, c.name, bytes.NewReader(object), int64(len(object)), 0, 1)
		require.Error(t, err)
	}
}

type recording struct {
	object []byte
	reads  [][2]int64 // offset and length
}

func (r *recording) ReadAt(p []byte, off int64) (int, error) {
	r.reads = append(r.reads, [2]int64{off, int64(len(p))})
	return bytes.NewReader(r.object).ReadAt(p, off)
}

func TestRange_ReadsOnlyNeededPieces(t *testing.T) {
	plain := pattern(3*mib + 100)
	object := sealed(t, plain)
	header := [2]int64{0, 20}
	piece := func(i int64) [2]int64 {
		if i == 3 {
			return [2]int64{20 + 3*full, 116}
		}
		return [2]int64{20 + i*full, full}
	}
	for _, c := range []struct {
		from, to int
		pieces   []int64
	}{
		{0, 1, []int64{0}}, {mib, mib + 1, []int64{1}}, {mib - 1, mib, []int64{0}}, {mib - 1, mib + 1, []int64{0, 1}},
		{mib + 5, 2 * mib, []int64{1}}, {3 * mib, 3*mib + 100, []int64{3}}, {0, 3*mib + 100, []int64{0, 1, 2, 3}},
		// An empty range still has one tag checked.
		{mib, mib, []int64{1}}, {3*mib + 100, 3*mib + 100, []int64{3}},
	} {
		src := &recording{object: object}
		r, err := DecryptRange(testKey(), name, src, int64(len(object)), int64(c.from), int64(c.to))
		require.NoError(t, err)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		require.True(t, bytes.Equal(plain[c.from:c.to], got), "%d %d", c.from, c.to)
		want := [][2]int64{header}
		for _, i := range c.pieces {
			want = append(want, piece(i))
		}
		require.Equal(t, want, src.reads, "%d %d", c.from, c.to)
	}
}

func TestRange_OutsideTheFile_Refused(t *testing.T) {
	object := sealed(t, pattern(100))
	src := &recording{object: object}
	for _, c := range [][2]int64{{-1, 0}, {0, -1}, {0, 101}, {101, 101}, {5, 4}, {math.MinInt64, math.MaxInt64},
		{math.MaxInt64, math.MaxInt64}, {0, math.MaxInt64}, {math.MinInt64, math.MinInt64}, {math.MaxInt64, math.MinInt64}} {
		_, err := DecryptRange(testKey(), name, src, int64(len(object)), c[0], c[1])
		require.ErrorIs(t, err, ErrRange, "%v", c)
		require.NotErrorIs(t, err, ErrCorrupt)
	}
	require.Empty(t, src.reads)
}

func TestRange_ImpossibleSize_IsCorrupt(t *testing.T) {
	sizes := []int64{math.MinInt64, -1, 0, 19, 20, 35, 20 + full + 1, 20 + full + 16, 20 + 2*full + 15}
	for _, size := range sizes {
		src := &recording{}
		_, err := DecryptRange(testKey(), name, src, size, 0, 0)
		require.ErrorIs(t, err, ErrCorrupt, size)
		require.Empty(t, src.reads)
		_, err = PlainSize(size)
		require.ErrorIs(t, err, ErrCorrupt, size)
	}
	// A size that the object does not have.
	object := sealed(t, pattern(2*mib+5))
	read := func(o []byte, size, from, to int64) error {
		r, err := DecryptRange(testKey(), name, bytes.NewReader(o), size, from, to)
		if err != nil {
			return err
		}
		_, err = io.ReadAll(r)
		return err
	}
	// Cut at a border, and the size of the cut object is told: the piece now at the end is refused.
	require.ErrorIs(t, read(object[:20+2*full], 20+2*full, mib, mib+1), ErrCorrupt)
	// Cut, and the size it had is told.
	require.ErrorIs(t, read(object[:20+2*full], int64(len(object)), 2*mib, 2*mib+1), ErrCorrupt)
	require.ErrorIs(t, read(object, math.MaxInt64, 1<<60, 1<<60+1), ErrCorrupt)
	require.ErrorIs(t, read(object, int64(len(object))-1, 2*mib, 2*mib+1), ErrCorrupt)
}

type failingAt struct{ err error }

func (f failingAt) ReadAt([]byte, int64) (int, error) { return 0, f.err }

func TestRange_SourceThatFails(t *testing.T) {
	boom := errors.New("boom")
	_, err := DecryptRange(testKey(), name, failingAt{boom}, 36, 0, 0)
	require.ErrorIs(t, err, ErrSource)
	require.ErrorIs(t, err, boom)
	require.NotErrorIs(t, err, ErrCorrupt)
}

func TestCorruptObject_LogAndErrorHoldNoSecret(t *testing.T) {
	var log bytes.Buffer
	logx.Setup(&log, "", false)
	defer logx.Setup(os.Stdout, "", false)
	plain := []byte("a secret line of a user's diary")
	object := sealed(t, plain)
	object[len(object)-1] ^= 1
	_, err := io.ReadAll(Decrypt(testKey(), name, bytes.NewReader(object)))
	require.ErrorIs(t, err, ErrCorrupt)
	require.Contains(t, log.String(), `"muninn.object.corrupt"`)
	// The id of the file, the most that the log can name.
	require.Contains(t, log.String(), "fil_00000000000000000000000003")
	derived, derr := objectKey(testKey(), object[4:20], name)
	require.NoError(t, derr)
	secrets := []string{string(plain)}
	for _, b := range [][]byte{testKey(), derived, object[4:20]} {
		secrets = append(secrets, string(b), hex.EncodeToString(b), base64.StdEncoding.EncodeToString(b))
	}
	testkit.AssertNoSecrets(t, log.Bytes(), secrets...)
	testkit.AssertNoSecrets(t, []byte(err.Error()), secrets...)
}
