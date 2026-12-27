//go:build integration

package app

import (
	"encoding/json"
	"fmt"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// The service `data` as a process against the real stores: a collection from its making to its end, writers at once
// among them, and what is left of it in the folders of the process, in its log and in the store.
func TestCollections_AsAProcess(t *testing.T) {
	s, ask, nothingLeft := dataSetup(t)
	logs := start(t, s, "data")
	send := func(want int, method, path, body string) map[string]any {
		t.Helper()
		status, answer, err := ask(method, path, body, nil)
		require.NoError(t, err)
		require.Equal(t, want, status, "%s\n%s", answer, logs.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(answer), &out))
		return out
	}
	const dimension = 256
	vector := func(first int) string {
		return "[" + fmt.Sprint(first) + strings.Repeat(",0.5", dimension-1) + "]"
	}
	upload := func(from, count int) string {
		var all []string
		for n := from; n < from+count; n++ {
			all = append(all, fmt.Sprintf(`{"id":"secretid%d","vector":%s,"text":"secrettext %d","tags":{"even":%t}}`, n, vector(n), n, n%2 == 0))
		}
		return `{"items":[` + strings.Join(all, ",") + `]}`
	}
	id := send(201, "POST", "collections", fmt.Sprintf(`{"path":"a/b","dimension":%d,"distance":"l2"}`, dimension))["id"].(string)
	path := "collections/" + id

	// Four at once, each with items of its own and all with one in common.
	done := make(chan error, 4)
	for n := range 4 {
		go func() {
			body := upload(1000*(n+1), 100)
			status, answer, err := ask("POST", path+"/items", strings.Replace(body, fmt.Sprintf("secretid%d", 1000*(n+1)), "common", 1), nil)
			if err == nil && status != 200 {
				err = fmt.Errorf("%d %s", status, answer)
			}
			done <- err
		}()
	}
	for range 4 {
		require.NoError(t, <-done, logs.String())
	}
	one := send(200, "GET", path, "")
	require.EqualValues(t, 4*99+1, one["items"])
	require.EqualValues(t, 4, one["segments"])
	send(200, "POST", path+"/items", upload(0, 500))
	require.EqualValues(t, 250+4*49+1, send(200, "DELETE", path+"/items", `{"filter":{"even":true}}`)["deleted"], "with the one in common")

	near := send(200, "POST", path+"/query", `{"vector":`+vector(0)+`,"k":3,"filter":{"even":false}}`)
	var got []string
	for _, i := range near["items"].([]any) {
		got = append(got, i.(map[string]any)["id"].(string)+" "+fmt.Sprint(i.(map[string]any)["distance"]))
	}
	require.Equal(t, []string{"secretid1 1", "secretid3 3", "secretid5 5"}, got)
	require.EqualValues(t, 400, mustStatus(t, ask, "POST", path+"/query", `{"vector":[1],"k":3}`))
	require.Len(t, send(200, "GET", "collections", "")["collections"], 1)

	send(200, "DELETE", path, "")
	require.Empty(t, send(200, "GET", "collections", "")["collections"])
	require.EqualValues(t, 404, mustStatus(t, ask, "GET", path, ""))
	require.NoError(t, logs.cmd.Process.Signal(syscall.SIGTERM))
	t.Cleanup(nothingLeft)
	require.NotContains(t, logs.String(), "secret")
	require.NotContains(t, logs.String(), "a/b")
}

func mustStatus(t *testing.T, ask sending, method, path, body string) int {
	t.Helper()
	status, _, err := ask(method, path, body, nil)
	require.NoError(t, err)
	return status
}
