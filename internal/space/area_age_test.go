package space

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/odin/pkg/errs"
)

const week = 7 * 24 * time.Hour

func TestArea_RulesOfAge(t *testing.T) {
	w, s := area(t)
	now := s.Now()
	s.Now = func() time.Time { return now }
	_, err := w.Rules(t.Context())
	require.True(t, errs.Is(err, "not_found"))
	rules := []Rule{{ID: "tmp", Prefix: "tmp/", Days: 1}, {ID: "logs", Prefix: "log", Days: 30}, {ID: "off", Prefix: "", Days: 1, Off: true}}
	require.NoError(t, w.SetRules(t.Context(), rules))
	got, err := w.Rules(t.Context())
	require.NoError(t, err)
	require.Equal(t, rules, got)

	long := "tmp/" + strings.Repeat("l", 300)
	for _, k := range []string{"tmp/a", "tmp/b/c", long, "tmp", "log/1", "keep"} {
		w.puts(t, k, k)
	}
	id := w.begin(t, "tmp/big")
	w.done(t, "tmp/big", id, w.part(t, "tmp/big", id, 1, []byte("x")))
	left := func() (out []string) {
		t.Helper()
		p, err := w.List(t.Context(), "", false, "", 100)
		require.NoError(t, err)
		for _, o := range p.Objects {
			out = append(out, o.Key)
		}
		return out
	}
	end := func(want int) {
		t.Helper()
		n, err := w.sp.EndByAge(t.Context(), now, week)
		require.NoError(t, err)
		require.Equal(t, want, n.Objects)
	}
	now = now.Add(23 * time.Hour)
	end(0)
	w.puts(t, "tmp/a", "new")
	now = now.Add(2 * time.Hour)
	end(3)
	require.Equal(t, []string{"keep", "log/1", "tmp", "tmp/a"}, left())
	require.Empty(t, w.below(s, partsDir))
	now = now.Add(30 * 24 * time.Hour)
	end(2)
	require.Equal(t, []string{"keep", "tmp"}, left())

	require.NoError(t, w.RemoveRules(t.Context()))
	require.NoError(t, w.RemoveRules(t.Context()))
}

// An object that is written over between the look and the removal stays.
func TestArea_RulesOfAge_WrittenOver(t *testing.T) {
	w, s := area(t)
	now := s.Now()
	s.Now = func() time.Time { return now }
	require.NoError(t, w.SetRules(t.Context(), []Rule{{ID: "all", Days: 1}}))
	w.puts(t, "a", "old")
	now = now.Add(25 * time.Hour)
	s.Before = func(op, key string) error {
		if op == "stat" && strings.HasPrefix(key, w.sp.id.Key(areaDir)) {
			s.Before = nil
			w.puts(t, "a", "new")
		}
		return nil
	}
	n, err := w.sp.EndByAge(t.Context(), now, week)
	require.NoError(t, err)
	require.Zero(t, n.Objects)
	require.Equal(t, "new", w.gets(t, "a", 0, -1))
}

func TestArea_UploadsEndByAge(t *testing.T) {
	w, s := area(t)
	now := s.Now()
	s.Now = func() time.Time { return now }
	old := w.begin(t, "a")
	w.part(t, "a", old, 1, []byte("x"))
	kept := w.begin(t, "kept")
	w.done(t, "kept", kept, w.part(t, "kept", kept, 1, []byte("kept")))

	// The parts of an object whose removal failed half way.
	lost := w.begin(t, "lost")
	w.done(t, "lost", lost, w.part(t, "lost", lost, 1, []byte("lost")))
	s.Before = func(op, key string) error {
		if op == "delete" && strings.Contains(key, partsDir) {
			return errs.New("store_unavailable")
		}
		return nil
	}
	require.Error(t, w.Delete(t.Context(), "lost"))
	s.Before = nil
	require.Len(t, w.below(s, partsDir+lost), 2)

	end := func(want int) {
		t.Helper()
		n, err := w.sp.EndByAge(t.Context(), now, week)
		require.NoError(t, err)
		require.Equal(t, AreaEnded{Uploads: want}, n)
	}
	now = now.Add(30 * time.Minute)
	end(0)
	require.Len(t, w.below(s, partsDir+lost), 2, "it is too young")
	now = now.Add(time.Hour)
	end(0)
	require.Empty(t, w.below(s, partsDir+lost))
	now = now.Add(week - 2*time.Hour)
	young := w.begin(t, "b")
	w.part(t, "b", young, 1, []byte("x"))
	now = now.Add(time.Hour)
	end(1)
	require.Empty(t, w.below(s, partsDir+old))
	require.Len(t, w.below(s, openDir), 1)
	require.Len(t, w.below(s, partsDir+young), 1)
	require.Equal(t, "kept", w.gets(t, "kept", 0, -1))
}
