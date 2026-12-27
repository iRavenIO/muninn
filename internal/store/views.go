package store

import (
	"encoding/json"
	"net/http"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// The sections of the safe.

// A section names at most a hundred columns with their words in a few languages.
const maxView = 256 << 10

// viewShown is a section as a user is given it: who else sees it is not told.
type viewShown struct {
	ID                 string            `json:"id"`
	Position           int               `json:"position"`
	Title              domain.Texts      `json:"title"`
	Description        domain.Texts      `json:"description"`
	Icon               string            `json:"icon"`
	Kind               string            `json:"kind"`
	Source             domain.ViewSource `json:"source"`
	Config             domain.ViewConfig `json:"config"`
	CanEdit            bool              `json:"can_edit"`
	MinTemplateVersion int               `json:"min_template_version"`
}

// viewAdmin is a section as who sets them is given it.
type viewAdmin struct {
	viewShown
	VisibleTo any    `json:"visible_to"`
	Enabled   bool   `json:"enabled"`
	Version   int64  `json:"version"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

func shownView(v domain.View) viewShown {
	if v.Description == nil {
		v.Description = domain.Texts{}
	}
	return viewShown{v.ID, v.Position, v.Title, v.Description, v.Icon, v.Kind, v.Source, v.Config, v.CanEdit,
		v.MinTemplateVersion}
}

func adminView(v domain.View) viewAdmin {
	out := viewAdmin{viewShown: shownView(v), VisibleTo: "all", Enabled: v.Enabled, Version: v.Version,
		CreatedAt: v.CreatedAt.UTC().Format(timeForm), UpdatedAt: v.UpdatedAt.UTC().Format(timeForm)}
	if !v.Everyone {
		out.VisibleTo = append([]string{}, v.Groups...)
	}
	return out
}

func shownViews(list []domain.View) map[string]any {
	out := []viewAdmin{}
	for _, v := range list {
		out = append(out, adminView(v))
	}
	return map[string]any{"views": out}
}

func viewRequest(r *http.Request) (who.ViewPatch, error) {
	var in struct {
		Version            int64           `json:"version"`
		Title              domain.Texts    `json:"title"`
		Description        domain.Texts    `json:"description"`
		Icon               *string         `json:"icon"`
		Kind               *string         `json:"kind"`
		Source             json.RawMessage `json:"source"`
		Config             json.RawMessage `json:"config"`
		VisibleTo          json.RawMessage `json:"visible_to"`
		CanEdit            *bool           `json:"can_edit"`
		Enabled            *bool           `json:"enabled"`
		MinTemplateVersion *int            `json:"min_template_version"`
	}
	if err := httpx.Decode(r, &in, maxView); err != nil {
		return who.ViewPatch{}, err
	}
	out := who.ViewPatch{Version: in.Version, Title: in.Title, Description: in.Description, Icon: in.Icon, Kind: in.Kind,
		CanEdit: in.CanEdit, Enabled: in.Enabled, MinTemplateVersion: in.MinTemplateVersion}
	if in.Source != nil && string(in.Source) != "null" {
		out.Source = &domain.ViewSource{}
		if err := domain.DecodeView("source", in.Source, out.Source); err != nil {
			return out, err
		}
	}
	if in.Config != nil && string(in.Config) != "null" {
		out.Config = &domain.ViewConfig{}
		if err := domain.DecodeView("config", in.Config, out.Config); err != nil {
			return out, err
		}
	}
	if in.VisibleTo == nil || string(in.VisibleTo) == "null" {
		return out, nil
	}
	var word string
	var list []string
	everyone := false
	switch {
	case json.Unmarshal(in.VisibleTo, &word) == nil && word == "all":
		everyone = true
	case json.Unmarshal(in.VisibleTo, &list) == nil:
		out.Groups = list
	default:
		return out, domain.ViewError("visible_to", "not_in_the_form")
	}
	out.Everyone = &everyone
	return out, nil
}

func (h *Handlers) views(w http.ResponseWriter, r *http.Request) error {
	list, err := h.Gate.ViewsFor(r.Context(), credential.From(r.Context()))
	if err != nil {
		return err
	}
	out := []viewShown{}
	for _, v := range list {
		out = append(out, shownView(v))
	}
	w.Header().Set("Cache-Control", "no-store")
	return httpx.JSON(w, http.StatusOK, map[string]any{"views": out})
}

func (h *Handlers) allViews(w http.ResponseWriter, r *http.Request) error {
	list, err := h.Gate.AllViews(r.Context(), credential.From(r.Context()))
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, shownViews(list))
}

func (h *Handlers) oneView(w http.ResponseWriter, r *http.Request) error {
	v, err := h.Gate.OneView(r.Context(), credential.From(r.Context()), r.PathValue("id"))
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, adminView(v))
}

func (h *Handlers) addView(w http.ResponseWriter, r *http.Request) error {
	in, err := viewRequest(r)
	if err != nil {
		return err
	}
	v, err := h.Gate.AddView(r.Context(), credential.From(r.Context()), r.Pattern, in)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusCreated, adminView(v))
}

func (h *Handlers) changeView(w http.ResponseWriter, r *http.Request) error {
	in, err := viewRequest(r)
	if err != nil {
		return err
	}
	v, err := h.Gate.ChangeView(r.Context(), credential.From(r.Context()), r.Pattern, r.PathValue("id"), in)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, adminView(v))
}

func (h *Handlers) removeView(w http.ResponseWriter, r *http.Request) error {
	if err := h.Gate.RemoveView(r.Context(), credential.From(r.Context()), r.PathValue("id")); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) orderViews(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		IDs []string `json:"ids"`
	}
	if err := httpx.Decode(r, &in, maxBody); err != nil {
		return err
	}
	list, err := h.Gate.OrderViews(r.Context(), credential.From(r.Context()), in.IDs)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, shownViews(list))
}
