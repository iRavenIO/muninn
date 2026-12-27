// Package embed asks Huginn for vectors of texts. It is the only model that Muninn
// calls. No text, vector or key comes into a log, an event or an error.
package embed

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

// What a call is for, as its tag says to Huginn.
const (
	Index      = "index"
	Collection = "collection"
	Query      = "query"
)

const (
	// MaxInputs and MaxCharacters are what one call takes.
	MaxInputs     = 64
	MaxCharacters = 100_000

	within = 30 * time.Second
	// again is how long after a call that nobody answered it is made once more.
	again = 500 * time.Millisecond
	// atOnce is how many calls of one request run at once.
	atOnce = 4
	// maxAnswer is far more than 64 vectors of the largest dimension take as JSON.
	maxAnswer = 16 << 20
)

// ErrInput is a call that was refused for what it holds: another text may be taken.
var ErrInput = errors.New("embed: the input is refused")

// Client makes the calls. Its fields are set once, before the first use.
type Client struct {
	// BaseURL is the public address of Odin: Muninn uses the door of every program.
	BaseURL string
	// Name is muninn.embed.name, empty when it is unset. Key opens muninn.embed.key; the client wipes what it gives, and
	// an error is a key that is not there or does not open.
	Name func() string
	Key  func(context.Context) ([]byte, error)
	HTTP *http.Client // nil is one of its own

	within, again time.Duration // of a test; 0 is the usual one
}

// Vectors are what the texts became, in their order, each as sqlbox stores it.
type Vectors struct {
	Name      string
	Dimension int
	List      [][]byte
}

func unset() error { return errs.New("embed_unavailable") }

// away is a call that failed. The caller can try again later.
func away(reason string) error {
	return errs.New("store_unavailable", map[string]any{"store": "embedding", "reason": reason})
}

// Set gives the name to call, or empty when there is none.
func (c *Client) Set() string {
	if c == nil || c.Name == nil {
		return ""
	}
	return c.Name()
}

// Embed gives a vector for each text: all of them or none. Without a name or a key it is embed_unavailable; when Huginn
// refuses or does not answer, store_unavailable; and ErrInput when it does not take a text.
func (c *Client) Embed(ctx context.Context, tag string, texts []string) (Vectors, error) {
	return c.As(ctx, c.Set(), tag, texts)
}

// As is Embed with another name than the one of now: what was made with a name can only be asked with it, until it is
// built anew.
func (c *Client) As(ctx context.Context, name, tag string, texts []string) (Vectors, error) {
	if c.Set() == "" {
		return Vectors{}, unset()
	}
	if name == "" || c.Key == nil {
		return Vectors{}, unset()
	}
	key, err := c.Key(ctx)
	if err != nil || len(key) == 0 {
		return Vectors{}, unset()
	}
	defer clear(key)
	out := Vectors{Name: name, List: make([][]byte, len(texts))}

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var (
		all   sync.WaitGroup
		mu    sync.Mutex
		first error
		turn  = make(chan struct{}, atOnce)
	)
	for _, p := range parts(texts) {
		all.Go(func() {
			turn <- struct{}{}
			defer func() { <-turn }()
			got, err := c.call(ctx, name, string(key), tag, texts[p[0]:p[1]])
			mu.Lock()
			defer mu.Unlock()
			if err == nil && out.Dimension != 0 && out.Dimension != len(got[0])/4 {
				err = away("form")
			}
			if err != nil {
				if first == nil {
					first = err
				}
				stop()
				return
			}
			out.Dimension = len(got[0]) / 4
			copy(out.List[p[0]:], got)
		})
	}
	all.Wait()
	if first != nil {
		return Vectors{}, first
	}
	return out, nil
}

// Learn asks what the name's vectors are like, by one call.
func (c *Client) Learn(ctx context.Context) (name string, dimension int, err error) {
	got, err := c.Embed(ctx, Collection, []string{"word"})
	if errors.Is(err, ErrInput) {
		err = away("refused")
	}
	return got.Name, got.Dimension, err
}

// parts shares the texts out among calls.
func parts(texts []string) (out [][2]int) {
	from, characters := 0, 0
	for i, t := range texts {
		n := utf8.RuneCountInString(t)
		if i > from && (i-from == MaxInputs || characters+n > MaxCharacters) {
			out = append(out, [2]int{from, i})
			from, characters = i, 0
		}
		characters += n
	}
	if from < len(texts) {
		out = append(out, [2]int{from, len(texts)})
	}
	return out
}

// call makes one call, and once more when nobody answered it.
func (c *Client) call(ctx context.Context, name, key, tag string, texts []string) ([][]byte, error) {
	limit, pause := c.within, c.again
	if limit == 0 {
		limit = within
	}
	if pause == 0 {
		pause = again
	}
	asked := ctx
	ctx, stop := context.WithTimeout(asked, limit)
	defer stop()
	body, err := json.Marshal(map[string]any{"model": name, "input": texts})
	if err != nil {
		return nil, errs.New("internal_error")
	}
	for try := 0; ; try++ {
		out, repeat, err := c.once(ctx, key, tag, body, len(texts))
		if err == nil || !repeat || try > 0 {
			if err != nil && asked.Err() == nil {
				logx.Event(ctx, "muninn.embed.failed", logx.ErrorKind(kind(err)), logx.Count(len(texts)))
			}
			return out, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(pause):
		}
	}
}

func kind(err error) logx.Word {
	var known *errs.Error
	if errors.As(err, &known) {
		switch known.Details["reason"] {
		case "refused":
			return "refused"
		case "form":
			return "form"
		}
	}
	if errors.Is(err, ErrInput) {
		return "input"
	}
	return "away"
}

// own follows no redirect: the key and the texts go to Huginn and nowhere else.
var own = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (c *Client) once(ctx context.Context, key, tag string, body []byte, want int) (out [][]byte, repeat bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.BaseURL, "/")+"/huginn/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, false, away("away")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Odin-Tag-Muninn", tag)
	client := c.HTTP
	if client == nil {
		client = own
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, true, away("away") // what the client says names the address
	}
	defer func() { _ = res.Body.Close() }()
	switch s := res.StatusCode; {
	case s == http.StatusOK:
	case s == http.StatusBadRequest || s == http.StatusRequestEntityTooLarge || s == http.StatusUnprocessableEntity:
		return nil, false, ErrInput
	case s == http.StatusBadGateway || s == http.StatusServiceUnavailable || s == http.StatusGatewayTimeout:
		return nil, true, away("away")
	default:
		// The ceiling, a key without the right, a name that is not there: asking again at once changes nothing.
		return nil, false, away("refused")
	}
	var answer struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxAnswer)).Decode(&answer); err != nil {
		if ctx.Err() != nil {
			return nil, false, away("away")
		}
		return nil, false, away("form")
	}
	if len(answer.Data) != want {
		return nil, false, away("form")
	}
	out = make([][]byte, want)
	dimension := len(answer.Data[0].Embedding)
	for _, d := range answer.Data {
		if d.Index < 0 || d.Index >= want || out[d.Index] != nil || len(d.Embedding) != dimension || dimension < 1 || dimension > domain.MaxDimension {
			return nil, false, away("form")
		}
		v := make([]byte, 0, 4*dimension)
		for _, x := range d.Embedding {
			f := float32(x)
			if math.IsInf(float64(f), 0) {
				return nil, false, away("form")
			}
			v = binary.LittleEndian.AppendUint32(v, math.Float32bits(f))
		}
		out[d.Index] = v
	}
	return out, false, nil
}
