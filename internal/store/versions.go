package store

import (
	"bufio"
	"io"
	"net/http"
	"strconv"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// The versions of a template.

func oneVersion(v domain.TemplateVersion) versionBody {
	return shownTemplate(domain.Template{Versions: []domain.TemplateVersion{v}}, v.Steps != nil).Versions[0]
}

func versionNumber(r *http.Request) (int, error) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 {
		return 0, errs.New("not_found")
	}
	return n, nil
}

// maxRevision is the largest body of a publish.
const maxRevision = 1 << 10

type stepsIn struct {
	Steps []domain.Step `json:"steps"`
	// Corrects names the version before, which this one takes the place of.
	Corrects int `json:"corrects"`
	// Revision is the one of the draft that was read; a change of another is refused.
	Revision string `json:"revision"`
}

func stepsRequest(r *http.Request) (stepsIn, error) {
	var in stepsIn
	if err := httpx.Decode(r, &in, maxTemplate); err != nil {
		return in, err
	}
	if len(in.Steps) == 0 {
		return in, errs.New("invalid_request", map[string]any{"field": "steps", "reason": "missing"})
	}
	for i := range in.Steps {
		in.Steps[i].EmbedName = "" // no request sets it
	}
	return in, nil
}

func (h *Handlers) templateVersions(w http.ResponseWriter, r *http.Request) error {
	t, err := h.Gate.TemplateOne(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"versions": shownTemplate(t, true).Versions})
}

func (h *Handlers) addVersion(w http.ResponseWriter, r *http.Request) error {
	in, err := stepsRequest(r)
	if err != nil {
		return err
	}
	v, err := h.Gate.AddVersion(r.Context(), credential.From(r.Context()), r.PathValue("id"), in.Steps, in.Corrects)
	if err != nil {
		return err
	}
	if r.Header.Get("Idempotency-Key") != "" {
		v.Steps = nil // the answer is kept for a repeat, and that is no place for what a template holds
	}
	return httpx.JSON(w, http.StatusCreated, oneVersion(v))
}

func (h *Handlers) changeVersion(w http.ResponseWriter, r *http.Request) error {
	n, err := versionNumber(r)
	if err != nil {
		return err
	}
	in, err := stepsRequest(r)
	if err != nil {
		return err
	}
	v, err := h.Gate.ChangeVersion(r.Context(), credential.From(r.Context()), r.PathValue("id"), n, in.Steps, in.Corrects, in.Revision)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, oneVersion(v))
}

func (h *Handlers) publishVersion(w http.ResponseWriter, r *http.Request) error {
	n, err := versionNumber(r)
	if err != nil {
		return err
	}
	var in struct {
		Revision string `json:"revision"`
	}
	// An empty body, however it is sent, names no revision.
	body := bufio.NewReader(r.Body)
	if _, err := body.Peek(1); err != io.EOF {
		r.Body = struct {
			io.Reader
			io.Closer
		}{body, r.Body}
		if err := httpx.Decode(r, &in, maxRevision); err != nil {
			return err
		}
	}
	v, err := h.Gate.PublishVersion(r.Context(), credential.From(r.Context()), r.PathValue("id"), n, in.Revision)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, oneVersion(v))
}

func (h *Handlers) tryVersion(w http.ResponseWriter, r *http.Request) error {
	n, err := versionNumber(r)
	if err != nil {
		return err
	}
	var in struct {
		Space string `json:"space"`
	}
	if err := httpx.Decode(r, &in, maxBody); err != nil {
		return err
	}
	changes, err := h.Gate.TryVersion(r.Context(), credential.From(r.Context()), r.Pattern, r.PathValue("id"), n, in.Space)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"changes": changes})
}

func (h *Handlers) failedSpaces(w http.ResponseWriter, r *http.Request) error {
	n, err := versionNumber(r)
	if err != nil {
		return err
	}
	list, next, err := h.Gate.FailedSpaces(r.Context(), r.PathValue("id"), n, r.URL.Query().Get("cursor"))
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"failed": list, "cursor": next})
}

func (h *Handlers) retryVersion(w http.ResponseWriter, r *http.Request) error {
	n, err := versionNumber(r)
	if err != nil {
		return err
	}
	if err := h.Gate.Retry(r.Context(), credential.From(r.Context()), r.PathValue("id"), n); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) catchUp(w http.ResponseWriter, r *http.Request) error {
	if err := h.Gate.StartCatchUp(r.Context(), credential.From(r.Context()), r.PathValue("id")); err != nil {
		return err
	}
	return httpx.NoContent(w)
}
