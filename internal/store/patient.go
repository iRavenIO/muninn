package store

import (
	"net/http"
	"time"
)

const (
	// stallAfter is how long a caller may take nothing of an answer before it is broken off.
	stallAfter = 2 * time.Minute
	// maxDownloads is how many files of one caller this copy sends at once.
	maxDownloads = 16
)

// patient moves the connection's write deadline on before each write: an answer may take as long as it takes, and a
// caller who reads nothing does not hold it for ever. It also lifts a write limit the server may have. The server
// takes the deadline off again after the answer.
type patient struct {
	http.ResponseWriter
	control *http.ResponseController
	stall   time.Duration
}

func (p patient) Write(b []byte) (int, error) {
	_ = p.control.SetWriteDeadline(time.Now().Add(p.stall)) // the connection's own clock, not the gate's
	return p.ResponseWriter.Write(b)
}

func (h *Handlers) patient(w http.ResponseWriter) http.ResponseWriter {
	stall := h.Stall
	if stall == 0 {
		stall = stallAfter
	}
	return patient{w, http.NewResponseController(w), stall}
}
