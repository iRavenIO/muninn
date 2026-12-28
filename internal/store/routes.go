// Package store is the service `store`: its routes and their handlers.
package store

import (
	"time"

	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// Handlers holds what the routes need. They have no way to a space but the gate.
type Handlers struct {
	// EmbeddingName is the name of now, which an order to build anew records.
	EmbeddingName func() string
	Gate          *who.Gate // Stop is closed when the service stops: who waits for a change is answered then.
	Stop          <-chan struct{}
	// After is the timer of a waiting request; nil means time.After.
	After func(time.Duration) <-chan time.Time

	// Stall is how long a caller may take nothing of an answer; 0 means stallAfter.
	Stall time.Duration

	waits, exports, downloads, templating perCaller
}

// Routes registers the routes of the service.
func (h *Handlers) Routes(r *authz.Router) {
	// The gate asks more of the caller than each rule does: a sign-in of one's own, and no key.
	member := authz.Rule{Permission: "muninn.content.read"}
	user := authz.Rule{AllowUser: true}
	r.Handle("POST /muninn/v1/spaces/{user}/access/requests", h.ask, member, httpx.Idempotent(), httpx.Body(maxBody))
	r.Handle("GET /muninn/v1/spaces/me/access/requests", h.asked, user)
	r.Handle("GET /muninn/v1/spaces/{user}/access/requests", h.mine, member)
	r.Handle("POST /muninn/v1/spaces/me/access/requests/{id}/answer", h.answer, user)
	r.Handle("DELETE /muninn/v1/spaces/me/access/grants/{id}", h.end, user)
	r.Handle("GET /muninn/v1/spaces/me/access", h.record, user)

	// Files. Who reaches which space is the gate's to say: these rules let in whoever
	// could reach any. None of them is httpx.Idempotent, which would hold a body in memory: the header
	// Idempotency-Key goes to the commit, which keeps it in the space itself.
	read := authz.Rule{Permission: "muninn.shared.read", AllowUser: true, UserScope: "muninn.user"}
	write := authz.Rule{Permission: "muninn.shared.write", AllowUser: true, UserScope: "muninn.user"}
	r.Handle("GET /muninn/v1/spaces", h.spaces, read)
	r.Handle("GET /muninn/v1/spaces/{space}", h.space, read)
	r.Handle("GET /muninn/v1/spaces/{space}/files", h.list, read)
	r.Handle("GET /muninn/v1/spaces/{space}/files/{file}", h.getFile, read)
	r.Handle("GET /muninn/v1/spaces/{space}/files/{file}/facts", h.facts, read)
	r.Handle("GET /muninn/v1/spaces/{space}/files/{file}/versions", h.versions, read)
	r.Handle("PUT /muninn/v1/spaces/{space}/files/{file}", h.putFile, write)
	r.Handle("POST /muninn/v1/spaces/{space}/files/{file}/move", h.move, write)
	r.Handle("DELETE /muninn/v1/spaces/{space}/files/{file}", h.deleteFile, write)
	r.Handle("POST /muninn/v1/spaces/{space}/files/{file}/restore", h.restore, write)
	r.Handle("POST /muninn/v1/spaces/{space}/commits", h.commits, write)
	r.Handle("GET /muninn/v1/spaces/{space}/changes", h.changes, read)
	r.Handle("GET /muninn/v1/spaces/{space}/export", h.export, read)
	r.Handle("GET /muninn/v1/spaces/{space}/refs/{file}/out", h.refsOut, read)
	r.Handle("GET /muninn/v1/spaces/{space}/refs/{file}/in", h.refsIn, read)
	r.Handle("GET /muninn/v1/spaces/{space}/refs/open", h.refsOpen, read)

	// Shared spaces as the panel manages them: members and keys alone.
	see, manage := authz.Rule{Permission: "muninn.spaces.read"}, authz.Rule{Permission: "muninn.shared.manage"}
	r.Handle("GET /muninn/v1/admin/spaces", h.adminSpaces, see)
	r.Handle("GET /muninn/v1/admin/shared", h.sharedList, see)
	r.Handle("GET /muninn/v1/admin/shared/{id}", h.sharedOne, see)
	r.Handle("POST /muninn/v1/admin/shared", h.addShared, manage, httpx.Idempotent(), httpx.Body(maxShared))
	r.Handle("PATCH /muninn/v1/admin/shared/{id}", h.changeShared, manage)
	r.Handle("DELETE /muninn/v1/admin/shared/{id}", h.removeShared, manage)

	// Templates likewise. A caller without the right is refused before the id is looked at.
	config := authz.Rule{Permission: "muninn.config.write"}
	r.Handle("GET /muninn/v1/admin/templates", h.templates, see)
	r.Handle("GET /muninn/v1/admin/templates/{id}", h.template, see)
	r.Handle("POST /muninn/v1/admin/templates", h.addTemplate, config, httpx.Idempotent(), httpx.Body(maxTemplate),
		httpx.CountBody(h.countedTemplate))
	r.Handle("PATCH /muninn/v1/admin/templates/{id}", h.changeTemplate, config)
	r.Handle("DELETE /muninn/v1/admin/templates/{id}", h.removeTemplate, config)
	r.Handle("GET /muninn/v1/admin/templates/{id}/versions", h.templateVersions, see)
	r.Handle("POST /muninn/v1/admin/templates/{id}/versions", h.addVersion, config, httpx.Idempotent(), httpx.Body(maxTemplate),
		httpx.CountBody(h.countedTemplate))
	r.Handle("PATCH /muninn/v1/admin/templates/{id}/versions/{n}", h.changeVersion, config, httpx.Body(maxTemplate))
	r.Handle("POST /muninn/v1/admin/templates/{id}/versions/{n}/try", h.tryVersion, config)
	r.Handle("POST /muninn/v1/admin/templates/{id}/versions/{n}/publish", h.publishVersion, config)
	r.Handle("GET /muninn/v1/admin/templates/{id}/versions/{n}/failed", h.failedSpaces, see)
	r.Handle("POST /muninn/v1/admin/templates/{id}/versions/{n}/retry", h.retryVersion, config)
	r.Handle("POST /muninn/v1/admin/templates/{id}/catch-up", h.catchUp, config)
	r.Handle("POST /muninn/v1/admin/reindex", h.reindex, config)
	r.Handle("GET /muninn/v1/admin/reindex", h.reindexing, config)

	// The sections of the safe. A user is shown theirs; who sets them is a member signed in themselves, as the gate
	// says: a key with the permission is refused there.
	r.Handle("GET /muninn/v1/views", h.views, user)
	r.Handle("GET /muninn/v1/admin/views", h.allViews, see)
	r.Handle("GET /muninn/v1/admin/views/{id}", h.oneView, see)
	r.Handle("POST /muninn/v1/admin/views", h.addView, config, httpx.Idempotent(), httpx.Body(maxView))
	r.Handle("PATCH /muninn/v1/admin/views/{id}", h.changeView, config)
	r.Handle("DELETE /muninn/v1/admin/views/{id}", h.removeView, config)
	r.Handle("POST /muninn/v1/admin/views/order", h.orderViews, config)
}
