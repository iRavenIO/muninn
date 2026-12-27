// Package embedtest is a Huginn that makes vectors of words, for tests.
package embedtest

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/iRavenIO/muninn/internal/embed"
)

// Name and key are what the client of a Huginn uses.
const (
	Name = "embedder"
	key  = "key-of-a-test"
)

// Huginn makes a vector with one number for each word, the same for words of one meaning. Its fields are changed under
// Set alone.
type Huginn struct {
	Name      string
	Dimension int
	Status    int // of every answer; 0 is as usual
	// Meet, if set, is called when a call arrives, before it is answered. It runs outside the lock.
	Meet func(inputs []string)
	// Limit answers 429 to a call for one text alone that has this in it.
	Limit  string
	Refuse string // a text that holds this is not taken

	mu    sync.Mutex
	calls []Call
	url   string
}

// Call is one request.
type Call struct {
	Tag, Model string
	Texts      []string
}

// meanings are words that mean the same.
var meanings = map[string]string{"automobile": "car", "vehicle": "car", "feline": "cat", "kitten": "cat"}

// New starts one.
func New(t testing.TB) *Huginn {
	h := &Huginn{Name: Name, Dimension: 64}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

// Client calls it.
func (h *Huginn) Client() *embed.Client {
	return &embed.Client{BaseURL: h.url, Name: func() string { h.mu.Lock(); defer h.mu.Unlock(); return h.Name },
		Key: func(context.Context) ([]byte, error) { return []byte(key), nil }}
}

// Set changes it.
func (h *Huginn) Set(f func(*Huginn)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f(h)
}

// Calls are the requests since the last look.
func (h *Huginn) Calls() []Call {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.calls
	h.calls = nil
	return out
}

func (h *Huginn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}
	if r.Method != http.MethodPost || r.URL.Path != "/huginn/v1/embeddings" || r.Header.Get("Authorization") != "Bearer "+key ||
		json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Input) == 0 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	h.mu.Lock()
	meet := h.Meet
	h.mu.Unlock()
	if meet != nil {
		meet(in.Input)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, Call{r.Header.Get("Odin-Tag-Muninn"), in.Model, in.Input})
	switch {
	case h.Limit != "" && len(in.Input) == 1 && strings.Contains(in.Input[0], h.Limit):
		w.WriteHeader(http.StatusTooManyRequests)
		return
	case h.Status != 0:
		w.WriteHeader(h.Status)
		return
	case h.Refuse != "" && slices.ContainsFunc(in.Input, func(s string) bool { return strings.Contains(s, h.Refuse) }):
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	type one struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	}
	var out []one
	for i, s := range in.Input {
		out = append(out, one{i, h.vector(s)})
	}
	slices.Reverse(out) // the numbers say the order
	_ = json.NewEncoder(w).Encode(map[string]any{"data": out})
}

func (h *Huginn) vector(s string) []float32 {
	v := make([]float32, h.Dimension)
	v[0] = 0.01 // a text without a word has a direction too
	for w := range strings.FieldsFuncSeq(strings.ToLower(s), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsNumber(c) }) {
		if m := meanings[w]; m != "" {
			w = m
		}
		sum := fnv.New32a()
		_, _ = sum.Write([]byte(w))
		v[int(sum.Sum32()>>8)%h.Dimension]++
	}
	return v
}
