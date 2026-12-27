package store

import (
	"encoding/json"
	"math"
	"net/http"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/show"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/httpx"
)

const (
	maxBody  = 4 << 10
	timeForm = show.TimeForm
)

type ref struct {
	ID string `json:"id"`
}

type request struct {
	ID      string  `json:"id"`
	Member  ref     `json:"member"`
	Reason  string  `json:"reason"`
	State   string  `json:"state"`
	AskedAt string  `json:"asked_at"`
	Until   *string `json:"until"`
	// Hours is in the list of an open request only: what a yes would hold for now.
	Hours int64 `json:"hours,omitempty"`
}

func shown(r domain.AccessRequest) request {
	out := request{ID: r.ID, Member: ref{r.Member}, Reason: r.Reason, State: r.State,
		AskedAt: r.AskedAt.UTC().Format(timeForm)}
	if !r.Until.IsZero() {
		until := r.Until.UTC().Format(timeForm)
		out.Until = &until
	}
	return out
}

func (h *Handlers) ask(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Reason string `json:"reason"`
	}
	if err := httpx.Decode(r, &body, maxBody); err != nil {
		return err
	}
	got, err := h.Gate.Ask(r.Context(), credential.From(r.Context()), r.PathValue("user"), body.Reason)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusCreated, shown(got))
}

func (h *Handlers) asked(w http.ResponseWriter, r *http.Request) error {
	got, err := h.Gate.Asked(r.Context(), credential.From(r.Context()))
	if err != nil {
		return err
	}
	out := make([]request, len(got))
	hours := h.Gate.Hours()
	for i, a := range got {
		out[i] = shown(a)
		if a.State == domain.Asked {
			out[i].Hours = hours
		}
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"requests": out})
}

// mine answers a member how their own last request to a user stands.
func (h *Handlers) mine(w http.ResponseWriter, r *http.Request) error {
	got, left, err := h.Gate.Mine(r.Context(), credential.From(r.Context()), r.PathValue("user"))
	if err != nil {
		return err
	}
	var out any
	if got != nil {
		a := shown(*got)
		out = map[string]any{"state": a.State, "asked_at": a.AskedAt, "until": a.Until,
			"retry_after": int(math.Ceil(left.Seconds()))}
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"request": out})
}

func (h *Handlers) answer(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Answer string          `json:"answer"`
		Hours  json.RawMessage `json:"hours"`
	}
	if err := httpx.Decode(r, &body, maxBody); err != nil {
		return err
	}
	if body.Answer != "yes" && body.Answer != "no" {
		return httpx.Invalid("answer")
	}
	// What is no whole number counts as none. It is read here so that a no ignores whatever stands there.
	var hours int64
	if json.Unmarshal(body.Hours, &hours) != nil {
		hours = 0
	}
	got, err := h.Gate.Answer(r.Context(), credential.From(r.Context()), r.PathValue("id"), body.Answer == "yes", hours)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, shown(got))
}

func (h *Handlers) end(w http.ResponseWriter, r *http.Request) error {
	if err := h.Gate.End(r.Context(), credential.From(r.Context()), r.PathValue("id")); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) record(w http.ResponseWriter, r *http.Request) error {
	page, err := httpx.ReadPage(r)
	if err != nil {
		return err
	}
	got, next, err := h.Gate.Records(r.Context(), credential.From(r.Context()), page.Cursor, page.Limit)
	if err != nil {
		return err
	}
	type opening struct {
		At     string  `json:"at"`
		Member ref     `json:"member"`
		Route  string  `json:"route"`
		File   *string `json:"file"`
		Query  *string `json:"query"`
		Basis  string  `json:"basis"`
		Grant  *string `json:"grant"`
	}
	out := struct {
		Records []opening `json:"records"`
		Next    *string   `json:"next_cursor"`
	}{Records: []opening{}}
	for _, o := range got {
		out.Records = append(out.Records, opening{o.At, ref{o.Member}, o.Route, o.File, o.Query, o.Basis, o.Grant})
	}
	if next != "" {
		out.Next = &next
	}
	return httpx.JSON(w, http.StatusOK, out)
}
