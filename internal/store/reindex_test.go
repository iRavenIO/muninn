package store

import (
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/stretchr/testify/require"
)

// The order has every text of the installation paid for again: owner and admin give it, and a key with the scope.
func TestReindex_WhoMayOrderIt(t *testing.T) {
	w := newWorld(t)
	order := func(token string) int {
		return w.do(token, "POST", "/muninn/v1/admin/reindex", strings.NewReader(`{"what":"meaning"}`), "Content-Type", "application/json").status
	}
	role := func(name string) string { _, token := w.member(name); return token }
	for name, token := range map[string]string{
		"developer": role("developer"), "reader": role("reader"), "user": w.token,
		"application":       w.issuer.AppToken(t, map[string]any{"sub": w.user}, "muninn.user", "muninn.config.write"),
		"key, other scopes": w.issuer.Key(t, "muninn.user", "muninn.shared.write", "muninn.shared.manage", "muninn.spaces.read"),
		"user's own key":    w.issuer.KeyWith(t, map[string]any{"user": w.user}, "muninn.user"),
	} {
		require.Equal(t, 403, order(token), name)
	}
	for name, token := range map[string]string{"owner": role("owner"), "admin": role("admin"), "key": w.issuer.Key(t, "muninn.config.write")} {
		require.Equal(t, 202, order(token), name)
		// One of a kind runs at a time, and the answer says what became of the first.
		again := w.do(token, "POST", "/muninn/v1/admin/reindex", strings.NewReader(`{"what":"meaning"}`), "Content-Type", "application/json")
		require.Equal(t, 409, again.status, name)
		require.Contains(t, string(again.body), `"code":"already_running"`)
		require.Contains(t, string(again.body), `"state":"running"`)
		orders := w.gate.Orders.(*whotest.Orders)
		running, err := orders.Orders(t.Context())
		require.NoError(t, err)
		require.NoError(t, orders.Finish(t.Context(), "meaning", running[0].Number, time.Now()))
	}
}
