//go:build integration

package app

import (
	"context"
	"encoding/json"
	"syscall"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// The services `data` and `index` as processes against the real stores and without an embedding name: an item of the
// memory is found once the index has followed, is found no more when it is forgotten, and its words are in no log.
func TestSearch_AsProcesses(t *testing.T) {
	s, ask, _ := dataSetup(t)
	stack := testkit.Stack(t)
	stack.Tenant = envOf(s.env, "ODIN_TENANT_ID")
	store := stack.Cache()
	require.NoError(t, stack.Queue().EnsureStreams(t.Context(), product))
	forget := func() {
		for _, k := range []string{"waiting", "deleted", "walk", "damaged"} {
			require.NoError(t, store.Del(context.Background(), cache.Key(product, "index", k)))
		}
		for _, k := range []string{cache.Key(product, "embed", "queue"), cache.Key(product, "index", "seen", s.user), cache.Key(product, "index", "behind", s.user)} {
			require.NoError(t, store.Del(context.Background(), k))
		}
	}
	forget()
	t.Cleanup(forget)
	data := start(t, s, "data")
	s.env = append(s.env, "MUNINN_WORK_DIR="+t.TempDir(), "ODIN_HTTP_ADDR="+freeAddress(t), "ODIN_INTERNAL_ADDR="+freeAddress(t))
	follower := start(t, s, "index")
	send := func(want int, method, path, body string) map[string]any {
		t.Helper()
		status, answer, err := ask(method, path, body, nil)
		require.NoError(t, err)
		require.Equal(t, want, status, "%s\n%s", answer, data.String())
		var out map[string]any
		if answer != "" {
			require.NoError(t, json.Unmarshal([]byte(answer), &out))
		}
		return out
	}
	m := send(201, "POST", "memory", `{"text":"the secretword of the garden","subject":"secretsubject"}`)
	at := "memory/" + m["id"].(string)
	hits := func() []any { return send(200, "POST", "search", `{"q":"secretword"}`)["hits"].([]any) }
	require.Eventually(t, func() bool { return len(hits()) == 1 }, 60*time.Second, 200*time.Millisecond, "%s", follower)
	got := send(200, "POST", "memory/recall", `{"q":"the garden","subject":"secretsubject"}`)
	require.Len(t, got["items"], 1)
	require.Equal(t, false, got["meaning"])
	require.Equal(t, "the secretword of the garden", got["items"].([]any)[0].(map[string]any)["text"])
	send(409, "POST", "search", `{"q":"secretword","mode":"meaning"}`)
	require.Equal(t, 2.0, send(200, "PATCH", at, `{"text":"a secretword again","base":1}`)["version"])
	send(204, "DELETE", at, "")
	require.Empty(t, hits())
	send(404, "GET", at, "")

	require.NoError(t, data.cmd.Process.Signal(syscall.SIGTERM))
	require.NotContains(t, data.String()+follower.String(), "secret")
}
