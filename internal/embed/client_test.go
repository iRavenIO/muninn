package embed_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/embed/embedtest"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

func TestTagSent(t *testing.T) {
	h := embedtest.New(t)
	for _, tag := range []string{embed.Index, embed.Collection, embed.Query} {
		got, err := h.Client().Embed(t.Context(), tag, []string{"one", "two"})
		require.NoError(t, err)
		require.Equal(t, embedtest.Name, got.Name)
		require.Equal(t, 64, got.Dimension)
		require.Equal(t, []embedtest.Call{{Tag: tag, Model: embedtest.Name, Texts: []string{"one", "two"}}}, h.Calls())
	}
}

// A call has 64 texts at most and 100,000 characters, and each vector comes back to its own text whatever the order.
func TestBatch_Max64(t *testing.T) {
	h := embedtest.New(t)
	texts := make([]string, 200)
	for i := range texts {
		texts[i] = "word" + strconv.Itoa(i)
	}
	got, err := h.Client().Embed(t.Context(), embed.Index, texts)
	require.NoError(t, err)
	calls, n := h.Calls(), 0
	require.Len(t, calls, 4)
	for _, c := range calls {
		require.LessOrEqual(t, len(c.Texts), embed.MaxInputs)
		n += len(c.Texts)
	}
	require.Equal(t, len(texts), n)
	for _, i := range []int{0, 63, 64, 199} {
		alone, err := h.Client().Embed(t.Context(), embed.Index, texts[i:i+1])
		require.NoError(t, err)
		require.True(t, bytes.Equal(alone.List[0], got.List[i]), "text %d has the vector of another", i)
	}
	h.Calls()

	long := strings.Repeat("x", 60_000)
	_, err = h.Client().Embed(t.Context(), embed.Index, []string{long, long, long})
	require.NoError(t, err)
	require.Len(t, h.Calls(), 3)
}

func TestFailures(t *testing.T) {
	for status, want := range map[int]struct {
		reason string
		calls  int
	}{
		401: {"refused", 1}, 402: {"refused", 1}, 403: {"refused", 1}, 404: {"refused", 1}, 429: {"refused", 1}, 302: {"refused", 1},
		502: {"away", 2}, 503: {"away", 2}, 504: {"away", 2},
	} {
		h := embedtest.New(t)
		h.Set(func(h *embedtest.Huginn) { h.Status = status })
		_, err := h.Client().Embed(t.Context(), embed.Query, []string{"a"})
		var e *errs.Error
		require.ErrorAs(t, err, &e, "%d", status)
		require.Equal(t, "store_unavailable", e.Code)
		require.Equal(t, map[string]any{"store": "embedding", "reason": want.reason}, e.Details)
		require.Len(t, h.Calls(), want.calls, "%d", status)
	}
	h := embedtest.New(t)
	h.Set(func(h *embedtest.Huginn) { h.Refuse = "bad" })
	_, err := h.Client().Embed(t.Context(), embed.Query, []string{"a", "bad"})
	require.ErrorIs(t, err, embed.ErrInput)
}

func TestNameUnset_NothingIsCalled(t *testing.T) {
	h := embedtest.New(t)
	noName, noKey, empty := h.Client(), h.Client(), h.Client()
	noName.Name = func() string { return "" }
	noKey.Key = func(context.Context) ([]byte, error) { return nil, errors.New("the key does not open") }
	empty.Key = func(context.Context) ([]byte, error) { return nil, nil }
	var none *embed.Client
	require.Empty(t, none.Set())
	for _, c := range []*embed.Client{none, noName, noKey, empty} {
		_, err := c.Embed(t.Context(), embed.Index, []string{"a"})
		require.True(t, errs.Is(err, "embed_unavailable"), "%v", err)
	}
	require.Empty(t, h.Calls())
}

// The key goes to Huginn alone: a redirect is not followed.
func TestRedirect_IsNotFollowed(t *testing.T) {
	var reached atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	c := embedtest.New(t).Client()
	c.BaseURL = srv.URL
	_, err := c.Embed(t.Context(), embed.Index, []string{"a"})
	require.True(t, errs.Is(err, "store_unavailable"))
	require.Zero(t, reached.Load())
}

// What is not an answer of vectors is refused whole.
func TestAnswer_OfAnotherForm(t *testing.T) {
	for name, body := range map[string]string{
		"no JSON":          `<html>`,
		"none":             `{"data":[]}`,
		"one too few":      `{"data":[{"index":0,"embedding":[1]}]}`,
		"one twice":        `{"data":[{"index":0,"embedding":[1]},{"index":0,"embedding":[1]}]}`,
		"out of range":     `{"data":[{"index":0,"embedding":[1]},{"index":2,"embedding":[1]}]}`,
		"two lengths":      `{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[1,2]}]}`,
		"empty vectors":    `{"data":[{"index":0,"embedding":[]},{"index":1,"embedding":[]}]}`,
		"no finite number": `{"data":[{"index":0,"embedding":[1e300]},{"index":1,"embedding":[1]}]}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		c := embedtest.New(t).Client()
		c.BaseURL = srv.URL
		_, err := c.Embed(t.Context(), embed.Index, []string{"a", "b"})
		srv.Close()
		var e *errs.Error
		require.ErrorAs(t, err, &e, name)
		require.Equal(t, "form", e.Details["reason"], name)
	}
	h := embedtest.New(t)
	got, err := h.Client().Embed(t.Context(), embed.Index, []string{""})
	require.NoError(t, err)
	require.InDelta(t, 0.01, math.Float32frombits(binary.LittleEndian.Uint32(got.List[0])), 1e-6)
}
