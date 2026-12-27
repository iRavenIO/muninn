package store

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMultiCommit_AllOrNothing(t *testing.T) {
	w := newWorld(t)
	a := w.file("a", 0, "one")
	b := w.file("b", 0, "two")
	got := w.commit(`[{"op":"put","path":"new.md","base":0,"part":"n","size":3,"media_type":"text/plain"},
		{"op":"put","file":"`+a+`","base":1,"part":"a","size":5},
		{"op":"move","file":"`+b+`","base":1,"path":"c"}]`, []part{{"n", "new"}, {"a", "three"}})
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, 3.0, got.json(t)["commit"])
	require.Equal(t, []string{"new.md", "a", "c"}, paths(t, got))
	require.Equal(t, "note", got.json(t)["files"].([]any)[0].(map[string]any)["kind"])
	require.Equal(t, "new", string(w.get(at("new.md")).body))
	require.Equal(t, "three", string(w.get(at("a")).body))

	before := w.versions()
	head := func() any { return w.get(root + "/me").json(t)["head"] }
	ok := `{"op":"put","path":"d","base":0,"part":"d","size":1}`
	for name, c := range map[string]struct {
		list  string
		parts []part
		code  string
	}{
		"one wrong base":     {`[` + ok + `,{"op":"delete","path":"a","base":1}]`, []part{{"d", "x"}}, "version_conflict"},
		"one path wrong":     {`[` + ok + `,{"op":"put","path":"..","base":0,"part":"e","size":1}]`, []part{{"d", "x"}, {"e", "x"}}, "path_invalid"},
		"one file not there": {`[` + ok + `,{"op":"delete","path":"zzz","base":1}]`, []part{{"d", "x"}}, "file_not_found"},
		"a part too short":   {`[{"op":"put","path":"d","base":0,"part":"d","size":9}]`, []part{{"d", "x"}}, "invalid_request"},
		"a part too long":    {`[{"op":"put","path":"d","base":0,"part":"d","size":1}]`, []part{{"d", "xy"}}, "invalid_request"},
		"an empty one long":  {`[{"op":"put","path":"d","base":0,"part":"d","size":0}]`, []part{{"d", "x"}}, "invalid_request"},
		"a part missing":     {`[` + ok + `]`, nil, "invalid_request"},
		"a part too many":    {`[` + ok + `]`, []part{{"d", "x"}, {"e", "x"}}, "invalid_request"},
		"a part no one asks": {`[{"op":"delete","path":"a","base":2}]`, []part{{"d", "x"}}, "invalid_request"},
		"parts out of order": {`[` + ok + `,{"op":"put","path":"e","base":0,"part":"e","size":1}]`, []part{{"e", "x"}, {"d", "x"}}, "invalid_request"},
		"no size":            {`[{"op":"put","path":"d","base":0,"part":"d"}]`, []part{{"d", "x"}}, "invalid_request"},
		"a size below zero":  {`[{"op":"put","path":"d","base":0,"part":"d","size":-1}]`, []part{{"d", "x"}}, "invalid_request"},
		"no base":            {`[{"op":"delete","path":"a"}]`, nil, "invalid_request"},
		"file and path":      {`[{"op":"delete","path":"a","file":"` + a + `","base":2}]`, nil, "invalid_request"},
		"neither":            {`[{"op":"delete","base":2}]`, nil, "invalid_request"},
		"twice one file":     {`[{"op":"delete","path":"a","base":2},{"op":"delete","file":"` + a + `","base":2}]`, nil, "invalid_request"},
		"a drop":             {`[{"op":"drop","file":"` + a + `","base":2}]`, nil, "invalid_request"},
		"a template":         {`[{"op":"template","base":0}]`, nil, "invalid_request"},
		"refs":               {`[{"op":"put","path":"d","base":0,"part":"d","size":1,"refs":["x"]}]`, []part{{"d", "x"}}, "invalid_request"},
		"nothing":            {`[]`, nil, "invalid_request"},
		"not a list":         {`{}`, nil, "invalid_request"},
		"unknown field":      {`[{"op":"delete","path":"a","base":2,"force":true}]`, nil, "invalid_request"},
		"a list too long":    {`[{"op":"delete","path":"` + strings.Repeat("a", 300<<10) + `","base":2}]`, nil, "invalid_request"},
	} {
		got := w.commit(c.list, c.parts)
		require.Equal(t, c.code, got.code(t), "%s: %s", name, got.body)
		require.Equal(t, before, w.versions(), "%s: nothing is kept", name)
		require.Equal(t, 3.0, head(), name)
	}
	many := make([]string, 101)
	for i := range many {
		many[i] = `{"op":"put","path":"m` + strconv.Itoa(i) + `","base":0,"part":"p","size":0}`
	}
	require.Equal(t, "invalid_request", w.commit("["+strings.Join(many, ",")+"]", nil).code(t))
	require.Equal(t, "invalid_request", w.post(root+"/me/commits", `[]`).code(t))

	// A purge in a commit removes the objects too, after it.
	got = w.commit(`[{"op":"purge","file":"`+a+`","base":2},{"op":"delete","path":"c","base":1}]`, nil,
		"Idempotency-Key", "once")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Empty(t, w.mem.under("/v/"+a+"/"))
	again := w.commit(`[{"op":"purge","file":"`+a+`","base":2},{"op":"delete","path":"c","base":1}]`, nil,
		"Idempotency-Key", "once")
	require.Equal(t, got.json(t)["commit"], again.json(t)["commit"], "%s", again.body)
}
