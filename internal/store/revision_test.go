package store

import (
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/stretchr/testify/require"
)

// Two members who read the same draft cannot both win: the second is told, and nothing of theirs is written.
func TestVersions_Revision_TwoWritersAtOnce(t *testing.T) {
	s, id := versionedWorld(t)
	at := templates + "/" + id + "/versions"
	folder := func(n string) string { return `{"steps":[{"step":"folder","path":"` + n + `"}]` }
	made := s.do(s.admin, "POST", at, js(folder("a")+"}"))
	require.Equal(t, 201, made.status, "%s", made.body)
	read := made.json(t)["revision"].(string)
	require.NotEmpty(t, read)
	stored := func() map[string]any {
		got := s.do(s.admin, "GET", at, nil)
		require.Equal(t, 200, got.status, "%s", got.body)
		return got.json(t)["versions"].([]any)[1].(map[string]any)
	}
	require.Equal(t, read, stored()["revision"], "every answer names the same")
	table := s.gate.Templates.(*whotest.Templates)
	// race sends two requests and lets neither write before both have read the draft.
	race := func(call string, one, two func() answer) (answer, answer) {
		var both sync.WaitGroup
		both.Add(2)
		table.Before = func(c string) {
			if c == call {
				both.Done()
				both.Wait()
			}
		}
		defer func() { table.Before = nil }()
		var a, b answer
		var done sync.WaitGroup
		done.Go(func() { a = one() })
		done.Go(func() { b = two() })
		done.Wait()
		return a, b
	}
	patch := func(n, revision string) func() answer {
		return func() answer { return s.do(s.admin, "PATCH", at+"/2", js(folder(n)+`,"revision":"`+revision+`"}`)) }
	}
	a, b := race("set_steps", patch("b", read), patch("c", read))
	require.ElementsMatch(t, []int{200, 409}, []int{a.status, b.status}, "%s %s", a.body, b.body)
	won, lost := a, b
	if a.status != 200 {
		won, lost = b, a
	}
	require.Equal(t, "version_conflict", lost.code(t))
	now := won.json(t)["revision"].(string)
	require.NotEqual(t, read, now)
	require.Equal(t, now, stored()["revision"])
	// One who read the old one publishes nothing.
	publish := func(revision string) answer {
		return s.do(s.admin, "POST", at+"/2/publish", js(`{"revision":"`+revision+`"}`))
	}
	got := publish(read)
	require.Equal(t, 409, got.status, "%s", got.body)
	require.Equal(t, "version_conflict", got.code(t))
	require.Equal(t, "draft", stored()["state"])
	// A change that comes between the reading and the writing of a publish wins, and nothing is published.
	table.Before = func(c string) {
		if c == "move" {
			table.Before = nil
			require.Equal(t, 200, patch("d", now)().status)
		}
	}
	got = publish(now)
	table.Before = nil
	require.Equal(t, 409, got.status, "%s", got.body)
	require.Equal(t, "version_conflict", got.code(t))
	require.Equal(t, "draft", stored()["state"])
	now = stored()["revision"].(string)
	require.Equal(t, 200, publish(now).status)
	require.Equal(t, "active", stored()["state"])
	require.Equal(t, now, stored()["revision"])
	require.Equal(t, 409, publish(read).status, "a repeat of an older one is told too")
	require.Equal(t, 200, publish(now).status)
}

// A change whose answer was lost and that is sent again is told that it is done, not that another was first.
func TestVersions_Revision_Repeated(t *testing.T) {
	s, id := versionedWorld(t)
	at := templates + "/" + id + "/versions"
	made := s.do(s.admin, "POST", at, js(`{"steps":[{"step":"folder","path":"a"}]}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	read := made.json(t)["revision"].(string)
	body := `{"steps":[{"step":"folder","path":"b"}],"revision":"` + read + `"}`
	first := s.do(s.admin, "PATCH", at+"/2", js(body))
	require.Equal(t, 200, first.status, "%s", first.body)
	again := s.do(s.admin, "PATCH", at+"/2", js(body))
	require.Equal(t, 200, again.status, "%s", again.body)
	require.Equal(t, first.json(t)["revision"], again.json(t)["revision"])
	other := s.do(s.admin, "PATCH", at+"/2", js(`{"steps":[{"step":"folder","path":"c"}],"revision":"`+read+`"}`))
	require.Equal(t, 409, other.status, "%s", other.body)

	// The list tells the same revision as the template does, though the table's list reads no steps.
	listed := s.do(s.admin, "GET", templates, nil)
	require.Equal(t, 200, listed.status, "%s", listed.body)
	require.Contains(t, string(listed.body), first.json(t)["revision"].(string))

	// An empty body is no revision, also one whose length is not told.
	published := s.do(s.admin, "POST", at+"/2/publish", struct{ io.Reader }{strings.NewReader("")})
	require.Equal(t, 200, published.status, "%s", published.body)
}
