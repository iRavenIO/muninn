// Package data is the service `data`: its routes and their handlers.
package data

import (
	"context"
	"math"
	"sync/atomic"
	"time"

	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// Handlers holds what the routes need. They have no way to a space but the gate.
type Handlers struct {
	Gate *who.Gate
	// QueryTime and ExecTime are how long statements may run, TableBytes how large a table file may be, and
	// MemoryBytes how much memory all statements of this copy may take together, with their bodies.
	QueryTime, ExecTime     func() time.Duration
	TableBytes, MemoryBytes func() int64
	// MemoryBound is the most that the container of this copy can give to one request. nil is no end.
	MemoryBound func() int64
	// MaxItems is how many items a collection may hold.
	MaxItems func() int64
	// Embed makes vectors of texts. nil, or one without a name, is a service without a search by meaning.
	Embed *embed.Client
	// callAfter is when a search may call it again after a call that failed, in nanoseconds.
	callAfter atomic.Int64

	// Bodies have a room of their own: who holds a body waits for the memory of its statement, and in one room bodies
	// alone could fill it, so that all wait for each other.
	room, bodies room
	slow         time.Duration // how long a body may take to come; 0 means stall
	opened       func()        // for tests: is called when a file lies in memory

	// What is kept of the collections, and bounds that a test may set; 0 means the usual one.
	known                       vec.Cache
	within                      time.Duration
	maxSegments, maxCollections int
}

// bodyMemory is what bodies may take together, an eighth of all. The rest is for the statements.
func (h *Handlers) bodyMemory() int64 { return h.MemoryBytes() / 8 }

func (h *Handlers) statementMemory() int64 { all := h.MemoryBytes(); return all - all/8 }

// bound is the most that one request may take, its body and its statement together.
func (h *Handlers) bound() int64 {
	if h.MemoryBound == nil {
		return math.MaxInt64
	}
	return h.MemoryBound()
}

// bodyBound is the most that the body of one request may take.
func (h *Handlers) bodyBound() int64 { return h.bound() / 8 }

// statementBound is what the body of this statement leaves of the bound.
func (h *Handlers) statementBound(p *place) int64 {
	all := h.bound()
	if p.body != nil {
		all -= p.body.size
	}
	return all
}

// take gives the statement of p its memory. Every statement and search takes it here.
func (h *Handlers) take(ctx context.Context, p *place, need int64) error {
	return p.take(ctx, need, h.statementMemory, func() int64 { return h.statementBound(p) })
}

const (
	maxQuery = 2 << 20 // the body of a query
	maxExec  = 8 << 20 // the body of a change
)

// Routes registers the routes of the service.
func (h *Handlers) Routes(r *authz.Router) {
	// Who reaches which space is the gate's to say: these rules let in whoever could reach any.
	read := authz.Rule{Permission: "muninn.shared.read", AllowUser: true, UserScope: "muninn.user"}
	write := authz.Rule{Permission: "muninn.shared.write", AllowUser: true, UserScope: "muninn.user"}
	r.Handle("POST /muninn/v1/spaces/{space}/sql/query", h.query, read)
	r.Handle("GET /muninn/v1/spaces/{space}/sql/schema", h.schema, read)
	// Four routes keep their answer in the cache, for it holds nothing but numbers, and their key in the commit as well:
	// that is what stops a second change when the cache is lost. No table keeps them: a space is not in a table, and
	// works without a leader of rqlite.
	r.Handle("POST /muninn/v1/spaces/{space}/sql/exec", h.exec, write, httpx.Idempotent(), httpx.Body(maxExec), httpx.CountBody(h.counted(false)))
	// Its answer holds a path, which is not to lie in the cache: the key goes into the commit.
	r.Handle("POST /muninn/v1/spaces/{space}/sql/create", h.create, write)

	r.Handle("GET /muninn/v1/spaces/{space}/collections", h.listCollections, read)
	r.Handle("GET /muninn/v1/spaces/{space}/collections/{collection}", h.getCollection, read)
	r.Handle("POST /muninn/v1/spaces/{space}/collections/{collection}/query", h.nearest, read)
	// The key of these two goes into the commit itself: no content comes into the cache, and the body is read once.
	r.Handle("POST /muninn/v1/spaces/{space}/collections", h.createCollection, write)
	r.Handle("POST /muninn/v1/spaces/{space}/collections/{collection}/items", h.putItems, write)
	r.Handle("DELETE /muninn/v1/spaces/{space}/collections/{collection}/items", h.deleteItems, write, httpx.Idempotent(), httpx.Body(maxDeleteBody), httpx.CountBody(h.counted(true)))
	r.Handle("DELETE /muninn/v1/spaces/{space}/collections/{collection}", h.deleteCollection, write, httpx.Idempotent(), httpx.Body(maxDescribeBody), httpx.CountBody(h.counted(true)))

	r.Handle("POST /muninn/v1/spaces/{space}/search", h.search, read)
	// Answers with content are not kept in the cache: the key of an item goes into the commit, and base guards a change.
	r.Handle("POST /muninn/v1/spaces/{space}/memory", h.remember, write)
	r.Handle("GET /muninn/v1/spaces/{space}/memory", h.memories, read)
	r.Handle("POST /muninn/v1/spaces/{space}/memory/recall", h.recall, read)
	r.Handle("GET /muninn/v1/spaces/{space}/memory/{id}", h.memory, read)
	r.Handle("PATCH /muninn/v1/spaces/{space}/memory/{id}", h.changeMemory, write)
	r.Handle("DELETE /muninn/v1/spaces/{space}/memory/{id}", h.forget, write, httpx.Idempotent(), httpx.CountBody(h.counted(true)))
}
