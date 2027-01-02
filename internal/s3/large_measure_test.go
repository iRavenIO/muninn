//go:build integration && measure

package s3_test

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// An object of 5 GiB goes in and out in one call, and the memory does not grow with it.
func TestMeasure_FiveGiB(t *testing.T) {
	const size = 5 << 30
	w := newWorldOn(t, realStore(t), time.Now())
	w.most = 6 << 30
	from := func() io.Reader { return io.LimitReader(rand.NewChaCha8([32]byte{1}), size) }
	sum := sha256.New()
	_, err := io.Copy(sum, from())
	require.NoError(t, err)
	want := hex.EncodeToString(sum.Sum(nil))

	began := time.Now()
	r := w.request(w.token, "PUT", "me/large", "", "", "X-Amz-Content-Sha256", want)
	r.Body, r.ContentLength = io.NopCloser(from()), size
	a := w.send(r)
	require.Equal(t, 200, a.status, a.body)
	t.Logf("in: %s", time.Since(began))

	began = time.Now()
	res, err := http.DefaultClient.Do(w.request(w.token, "GET", "me/large", "", ""))
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	sum.Reset()
	_, err = io.Copy(sum, res.Body)
	require.NoError(t, err)
	require.Equal(t, want, hex.EncodeToString(sum.Sum(nil)))
	t.Logf("out: %s", time.Since(began))

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	t.Logf("memory taken from the system: %d MB", m.Sys>>20)
	require.Less(t, m.Sys, uint64(512<<20))
	require.Equal(t, 204, w.do("DELETE", "me/large", "", "").status)
}
