package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	root "github.com/iRavenIO/muninn"
	"github.com/iRavenIO/odin/pkg/rq"
	"github.com/stretchr/testify/require"
)

// A service that has had a leader and the migrations stays ready while its node still reads, and only then: the spaces
// that are there work without a leader, and were every copy unready no request would reach one.
func TestReady_WithoutALeader(t *testing.T) {
	var leader, node atomic.Bool
	var migrations atomic.Value
	migrations.Store("9999")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !node.Load() || !leader.Load() && r.URL.Query().Get("level") != "none" {
			http.Error(w, "leader not found", http.StatusServiceUnavailable)
			return
		}
		b, _ := io.ReadAll(r.Body)
		n := "1"
		if strings.Contains(string(b), "schema_migration") {
			n = migrations.Load().(string)
		}
		_, _ = w.Write([]byte(`{"results":[{"columns":["n"],"types":["integer"],"values":[[` + n + `]]}]}`))
	}))
	defer srv.Close()
	copyOf := func() *program {
		db, err := rq.Open(srv.URL)
		require.NoError(t, err)
		return &program{db: db, files: root.Migrations}
	}
	p := copyOf()
	node.Store(true)
	require.False(t, p.tablesReady(t.Context()), "it never saw a leader")
	leader.Store(true)
	require.True(t, p.tablesReady(t.Context()))
	leader.Store(false)
	require.True(t, p.tablesReady(t.Context()))
	require.False(t, copyOf().tablesReady(t.Context()), "a new copy does not know its migrations")
	node.Store(false)
	require.False(t, p.tablesReady(t.Context()))
	node.Store(true)
	leader.Store(true)
	migrations.Store("0")
	require.False(t, p.tablesReady(t.Context()), "migrations that are known to be behind")
}
