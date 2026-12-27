package store

import (
	"net/http"

	"github.com/iRavenIO/odin/pkg/httpx"
)

// adminSpaces answers the numbers of the users' spaces. No path and nothing else of their content is in it.
func (h *Handlers) adminSpaces(w http.ResponseWriter, r *http.Request) error {
	page, err := httpx.ReadPage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	got, next, err := h.Gate.UserSpaces(r.Context(), q.Get("sort"), q.Get("cursor"), page.Limit)
	if err != nil {
		return err
	}
	var more *string
	if next != "" {
		more = &next
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"spaces": got, "next_cursor": more})
}
