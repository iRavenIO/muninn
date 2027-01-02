package sign

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/minio/minio-go/v7/pkg/signer"
	"github.com/stretchr/testify/require"
)

const token = "token-of-a-test"

// at parses a request and gives the time at which it was signed.
func at(t *testing.T, raw []byte) (*http.Request, time.Time) {
	t.Helper()
	r, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(raw)))
	require.NoError(t, err)
	when, err := time.Parse(timeForm, r.Header.Get("X-Amz-Date"))
	require.NoError(t, err)
	return r, when
}

func whole(r *http.Request, when time.Time) ([]byte, error) {
	s, err := Read(r, when)
	if err == nil {
		err = s.Check(r)
	}
	if err != nil {
		return nil, err
	}
	b, err := s.Body(r)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(iotest.HalfReader(b))
}

func code(t *testing.T, err error) string {
	t.Helper()
	var e *Error
	require.ErrorAs(t, err, &e)
	return e.Code
}

// The requests were recorded from boto3 1.45, the AWS SDK for JavaScript 3, the AWS command line 2.7 and rclone, which all signed
// with the secret of the token.
func TestRecorded(t *testing.T) {
	files, err := filepath.Glob("testdata/*.http")
	require.NoError(t, err)
	require.Len(t, files, 14)
	bodies := map[string]string{"boto3-01-put": "hello world", "boto3-02-put": "abc", "js-01-put": "hello", "js-02-put": "hello stream",
		"cli-01-put": "hello aws", "rclone-02-put": "hello aws"}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".http")
		raw, err := os.ReadFile(f)
		require.NoError(t, err)
		r, when := at(t, raw)
		if r.Method != http.MethodPut {
			s, err := Read(r, when)
			require.NoError(t, err, name)
			require.NoError(t, s.Check(r), name)
			continue
		}
		got, err := whole(r, when)
		require.NoError(t, err, name)
		require.Equal(t, bodies[name], string(got), name)

		// One byte of the body is another one.
		r, when = at(t, bytes.Replace(raw, []byte("hello"), []byte("hallo"), 1))
		if strings.Contains(bodies[name], "hello") {
			_, err = whole(r, when)
			require.Contains(t, []string{"BadDigest", "XAmzContentSHA256Mismatch"}, code(t, err), name)
		}
		// The body is cut off.
		r, when = at(t, raw[:bytes.LastIndex(raw, []byte(bodies[name][len(bodies[name])-2:]))+1])
		_, err = whole(r, when)
		require.Error(t, err, name)
	}
}

func TestRead_Refused(t *testing.T) {
	raw, err := os.ReadFile("testdata/boto3-01-put.http")
	require.NoError(t, err)
	for name, c := range map[string]struct {
		change func(r *http.Request)
		want   string
	}{
		"another key of the object":   {func(r *http.Request) { r.URL.Path += "x" }, "SignatureDoesNotMatch"},
		"another bucket":              {func(r *http.Request) { r.URL.Path = strings.Replace(r.URL.Path, "/me/", "/you/", 1) }, "SignatureDoesNotMatch"},
		"another token":               {func(r *http.Request) { r.Header.Set("X-Amz-Security-Token", "other") }, "SignatureDoesNotMatch"},
		"another host":                {func(r *http.Request) { r.Host = "other" }, "SignatureDoesNotMatch"},
		"a question more":             {func(r *http.Request) { r.URL.RawQuery = "acl" }, "SignatureDoesNotMatch"},
		"metadata that is not signed": {func(r *http.Request) { r.Header.Set("X-Amz-Meta-Two", "x") }, "AccessDenied"},
		"no token":                    {func(r *http.Request) { r.Header.Del("X-Amz-Security-Token") }, "AccessDenied"},
		"no signature":                {func(r *http.Request) { r.Header.Del("Authorization") }, "AccessDenied"},
		"a bearer without a token":    {func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") }, "InvalidRequest"},
		"a bearer and a signature":    {func(r *http.Request) { r.Header.Add("Authorization", "Bearer x") }, "InvalidRequest"},
		"another kind":                {func(r *http.Request) { r.Header.Set("Authorization", "Basic x") }, "InvalidRequest"},
		"another region": {func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "/odin/s3", "/eu-west-1/s3", 1))
		}, "AuthorizationHeaderMalformed"},
		"another access key": {func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "odin/", "AKIA/", 1))
		}, "InvalidAccessKeyId"},
		"a presigned address": {func(r *http.Request) { r.URL.RawQuery = "X-Amz-Signature=x" }, "NotImplemented"},
	} {
		r, when := at(t, raw)
		c.change(r)
		_, err := whole(r, when)
		require.Equal(t, c.want, code(t, err), name)
	}
	for _, apart := range []time.Duration{MostApart + time.Second, -MostApart - time.Second} {
		r, when := at(t, raw)
		_, err := whole(r, when.Add(apart))
		require.Equal(t, "RequestTimeTooSkewed", code(t, err))
	}
}

type digest struct{ hash.Hash }

func (digest) Close() {}

// chunked lets another implementation sign a body in chunks.
func chunked(t *testing.T, body string, trailer http.Header) []byte {
	t.Helper()
	r, err := http.NewRequest(http.MethodPut, "http://door/muninn/s3/me/key", strings.NewReader(body))
	require.NoError(t, err)
	r.Trailer = trailer
	r = signer.StreamingSignV4(r, AccessKey, Secret(token), token, Region, int64(len(body)), time.Now().UTC(), digest{sha256.New()})
	var raw bytes.Buffer
	require.NoError(t, r.Write(&raw))
	return raw.Bytes()
}

func TestBody_SignedChunks(t *testing.T) {
	body := strings.Repeat("0123456789", 20_000) // four chunks
	for name, trailer := range map[string]http.Header{
		"without a trailer": nil,
		"with one":          {"X-Amz-Checksum-Crc32c": {"2QLB+w=="}},
	} {
		raw := chunked(t, body, trailer)
		r, when := at(t, raw)
		got, err := whole(r, when)
		if trailer != nil {
			// The sum is a wrong one, and everything before it is right.
			require.Equal(t, "BadDigest", code(t, err), name)
			require.Equal(t, body, string(got), name)
			continue
		}
		require.NoError(t, err, name)
		require.Equal(t, body, string(got), name)
		for what, change := range map[string][2]string{
			"another byte":             {"0123456789", "1123456789"},
			"another signature":        {"chunk-signature=", "chunk-signature=0"},
			"a chunk that is left out": {"10000;", "0;"},
			"a chunk of no length":     {"10000;", "x;"},
		} {
			r, when = at(t, bytes.Replace(raw, []byte(change[0]), []byte(change[1]), 1))
			_, err = whole(r, when)
			require.Error(t, err, what)
		}
	}
}

func TestBody_ChunksBehindABearerToken(t *testing.T) {
	body := strings.Repeat("0123456789", 20_000)
	read := func(raw []byte) ([]byte, error) {
		r, when := at(t, raw)
		r.Header.Set("Authorization", "Bearer "+token)
		return whole(r, when)
	}
	raw := chunked(t, body, nil)
	got, err := read(bytes.Replace(raw, []byte("chunk-signature="), []byte("chunk-signature=0"), 1))
	require.NoError(t, err)
	require.Equal(t, body, string(got))

	_, err = read(bytes.Replace(raw, []byte("10000;"), []byte("0;"), 1))
	require.Error(t, err, "a chunk that is left out")
	_, err = read(chunked(t, body, http.Header{"X-Amz-Checksum-Crc32c": {"2QLB+w=="}}))
	require.Equal(t, "BadDigest", code(t, err))
}

func TestSums_OfTheWordThatEverybodyUses(t *testing.T) {
	for algo, want := range map[string]string{"crc32": "y/Q5Jg==", "crc32c": "4waSgw==", "crc64nvme": "rosUhgp5mIg=",
		"sha1": "98O8HYCOBHMq32eZZczDTKeuNEE="} {
		h := sums[algo]()
		h.Write([]byte("123456789"))
		b := &Body{made: map[string]hash.Hash{algo: h}, wanted: map[string]string{algo: want}}
		require.ErrorIs(t, b.end(), io.EOF, algo)
	}
}

func TestEncoding(t *testing.T) {
	require.Equal(t, "gzip", Encoding("aws-chunked, gzip"))
	require.Equal(t, "gzip", Encoding("gzip,aws-chunked"))
	require.Empty(t, Encoding("aws-chunked"))
	require.Empty(t, Encoding(""))
}
