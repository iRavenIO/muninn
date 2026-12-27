package store

import (
	"io"
	"net/http"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// The templates of new spaces as the panel manages them.

// maxTemplate is the largest request that makes a template. What it holds is bounded by itself, as it is stored.
const maxTemplate = 2 << 20

// maxTemplating is how many such bodies of one caller this copy holds for their keys.
const maxTemplating = 2

type versionBody struct {
	Version      int     `json:"version"`
	State        string  `json:"state"`
	MadeBy       string  `json:"made_by"`
	MadeAt       string  `json:"made_at"`
	ActivatedAt  *string `json:"activated_at"`
	SpacesDone   int64   `json:"spaces_done"`
	SpacesFailed int64   `json:"spaces_failed"`
	// Steps is told only by the route of one template.
	Steps    *[]domain.Step `json:"steps,omitempty"`
	Corrects int            `json:"corrects,omitempty"`
	Revision string         `json:"revision"`
}

type templateBody struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	For       string        `json:"for"`
	Default   bool          `json:"is_default"`
	InUse     bool          `json:"in_use"`
	Version   int64         `json:"version"`
	CreatedAt string        `json:"created_at"`
	UpdatedAt string        `json:"updated_at"`
	Versions  []versionBody `json:"versions"`
}

func shownTemplate(t domain.Template, steps bool) templateBody {
	at := func(t time.Time) string { return t.UTC().Format(domain.TimeForm) }
	out := templateBody{ID: t.ID, Name: t.Name, For: t.For, Default: t.Default, InUse: t.Used, Version: t.Version,
		CreatedAt: at(t.CreatedAt), UpdatedAt: at(t.UpdatedAt), Versions: []versionBody{}}
	for _, v := range t.Versions {
		b := versionBody{Version: v.Version, State: v.State, MadeBy: v.MadeBy, MadeAt: at(v.MadeAt), SpacesDone: v.SpacesDone,
			SpacesFailed: v.SpacesFailed, Corrects: v.Corrects, Revision: v.Revision}
		if !v.ActivatedAt.IsZero() {
			s := at(v.ActivatedAt)
			b.ActivatedAt = &s
		}
		if steps {
			list := append([]domain.Step{}, v.Steps...)
			b.Steps = &list
		}
		out.Versions = append(out.Versions, b)
	}
	return out
}

// itemIn is one thing that a new space starts with: a path, and exactly one of the others.
type itemIn struct {
	Path       string    `json:"path"`
	Note       *string   `json:"note"`
	Table      *[]string `json:"table"`
	Folder     bool      `json:"folder"`
	Collection *struct {
		Embed     bool   `json:"embed"`
		Dimension int    `json:"dimension"`
		Distance  string `json:"distance"`
	} `json:"collection"`
}

func (in itemIn) step() (domain.Step, bool) {
	out, kinds := domain.Step{Path: in.Path}, 0
	if in.Note != nil {
		out.Step, out.Text = domain.StepNote, *in.Note
		kinds++
	}
	if in.Table != nil {
		out.Step, out.Statements = domain.StepTable, *in.Table
		kinds++
	}
	if in.Folder {
		out.Step = domain.StepFolder
		kinds++
	}
	if c := in.Collection; c != nil {
		out.Step, out.Embed, out.Dimension, out.Distance = domain.StepCollection, c.Embed, c.Dimension, c.Distance
		kinds++
	}
	return out, kinds == 1
}

func (h *Handlers) templates(w http.ResponseWriter, r *http.Request) error {
	all, err := h.Gate.TemplateList(r.Context())
	if err != nil {
		return err
	}
	out := []templateBody{}
	for _, t := range all {
		out = append(out, shownTemplate(t, false))
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"templates": out})
}

func (h *Handlers) template(w http.ResponseWriter, r *http.Request) error {
	t, err := h.Gate.TemplateOne(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, shownTemplate(t, true))
}

// addTemplate answers without what the template holds: the answer is kept for a repeat, and that is no place for it.
// countedTemplate reads the body of a template that comes with an Idempotency-Key, which is before the key is looked up:
// so many of one caller at once in this copy, so that what is held for one is bounded.
func (h *Handlers) countedTemplate(_ http.ResponseWriter, r *http.Request, most int64) ([]byte, *http.Request, func(), error) {
	end, err := h.templating.take(r.Context(), maxTemplating)
	if err != nil {
		return nil, nil, nil, err
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, most+1))
	if err != nil {
		end()
		return nil, nil, nil, errs.New("invalid_request")
	}
	return body, r, end, nil
}

func (h *Handlers) addTemplate(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name    *string   `json:"name"`
		For     string    `json:"for"`
		Default bool      `json:"is_default"`
		Items   *[]itemIn `json:"items"`
	}
	if err := httpx.Decode(r, &in, maxTemplate); err != nil {
		return err
	}
	if in.Items == nil {
		return httpx.Invalid("items")
	}
	if len(*in.Items) > domain.MaxSteps {
		return errs.New("invalid_request", map[string]any{"field": "items", "reason": "too_many", "max": domain.MaxSteps})
	}
	q := domain.TemplateRequest{Name: in.Name, For: in.For, Default: &in.Default, Steps: []domain.Step{}}
	for i, item := range *in.Items {
		s, one := item.step()
		if !one {
			return domain.StepError(i, "step")
		}
		q.Steps = append(q.Steps, s)
	}
	t, err := h.Gate.AddTemplate(r.Context(), credential.From(r.Context()), q)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusCreated, shownTemplate(t, false))
}

func (h *Handlers) changeTemplate(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Version int64   `json:"version"`
		Name    *string `json:"name"`
		Default *bool   `json:"is_default"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	t, err := h.Gate.ChangeTemplate(r.Context(), credential.From(r.Context()), r.PathValue("id"),
		domain.TemplateRequest{Version: in.Version, Name: in.Name, Default: in.Default})
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, shownTemplate(t, false))
}

func (h *Handlers) removeTemplate(w http.ResponseWriter, r *http.Request) error {
	if err := h.Gate.RemoveTemplate(r.Context(), credential.From(r.Context()), r.PathValue("id")); err != nil {
		return err
	}
	return httpx.NoContent(w)
}
