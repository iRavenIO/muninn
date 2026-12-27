package store

import (
	"net/http"

	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// reindex takes the order and answers at once: the work goes on space by space, and is paid from the embedding key.
func (h *Handlers) reindex(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		What string `json:"what"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := h.Gate.Reindex(r.Context(), credential.From(r.Context()), in.What, h.name()); err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusAccepted, map[string]any{"what": in.What})
}

// reindexing tells how the orders go or ended.
func (h *Handlers) reindexing(w http.ResponseWriter, r *http.Request) error {
	orders, err := h.Gate.Reindexing(r.Context())
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"orders": orders})
}

func (h *Handlers) name() string {
	if h.EmbeddingName == nil {
		return ""
	}
	return h.EmbeddingName()
}
