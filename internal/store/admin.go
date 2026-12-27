package store

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// The shared spaces as the panel manages them.

const (
	allUsers = "all_users"
	// A request names at most a thousand groups twice.
	maxShared = 128 << 10
)

type sharedBody struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Read        any      `json:"read"`
	Write       []string `json:"write"`
	TemplateID  *string  `json:"template_id"`
	State       string   `json:"state"`
	Version     int64    `json:"version"`
	CreatedBy   string   `json:"created_by"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
}

func shownShared(r domain.SharedRow) sharedBody {
	at := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
	out := sharedBody{ID: r.ID, Name: r.Name, Description: r.Description, Read: r.Read, Write: r.Write, State: "ready",
		Version: r.Version, CreatedBy: r.CreatedBy, CreatedAt: at(r.CreatedAt), UpdatedAt: at(r.UpdatedAt)}
	if r.Everyone {
		out.Read = allUsers
	} else if r.Read == nil {
		out.Read = []string{}
	}
	if r.Write == nil {
		out.Write = []string{}
	}
	if r.Making {
		out.State = "making"
	}
	if r.TemplateID != "" {
		out.TemplateID = &r.TemplateID
	}
	return out
}

type sharedIn struct {
	Version     int64           `json:"version"`
	Name        *string         `json:"name"`
	Description *string         `json:"description"`
	Read        json.RawMessage `json:"read"`
	Write       *[]string       `json:"write"`
	TemplateID  *string         `json:"template_id"`
}

func sharedRequest(r *http.Request) (domain.SharedRequest, error) {
	var in sharedIn
	if err := httpx.Decode(r, &in, maxShared); err != nil {
		return domain.SharedRequest{}, err
	}
	out := domain.SharedRequest{Version: in.Version, Name: in.Name, Description: in.Description, Write: in.Write,
		TemplateID: in.TemplateID}
	if in.Read == nil || string(in.Read) == "null" {
		return out, nil
	}
	var word string
	var list []string
	everyone := false
	switch {
	case json.Unmarshal(in.Read, &word) == nil && word == allUsers:
		everyone = true
	case json.Unmarshal(in.Read, &list) == nil:
		out.Read = &list
	default:
		return out, httpx.Invalid("read")
	}
	out.Everyone = &everyone
	return out, nil
}

func (h *Handlers) sharedList(w http.ResponseWriter, r *http.Request) error {
	rows, err := h.Gate.SharedList(r.Context())
	if err != nil {
		return err
	}
	out := []sharedBody{}
	for _, row := range rows {
		out = append(out, shownShared(row))
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"spaces": out})
}

func (h *Handlers) sharedOne(w http.ResponseWriter, r *http.Request) error {
	row, err := h.Gate.SharedOne(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, shownShared(row))
}

func (h *Handlers) addShared(w http.ResponseWriter, r *http.Request) error {
	in, err := sharedRequest(r)
	if err != nil {
		return err
	}
	if in.Write == nil {
		in.Write = &[]string{}
	}
	row, err := h.Gate.AddShared(r.Context(), credential.From(r.Context()), in)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusCreated, shownShared(row))
}

func (h *Handlers) changeShared(w http.ResponseWriter, r *http.Request) error {
	in, err := sharedRequest(r)
	if err != nil {
		return err
	}
	row, err := h.Gate.ChangeShared(r.Context(), credential.From(r.Context()), r.PathValue("id"), in)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, shownShared(row))
}

func (h *Handlers) removeShared(w http.ResponseWriter, r *http.Request) error {
	if err := h.Gate.RemoveShared(r.Context(), credential.From(r.Context()), r.PathValue("id")); err != nil {
		return err
	}
	return httpx.NoContent(w)
}
