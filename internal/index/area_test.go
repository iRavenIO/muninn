package index

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/odin/pkg/errs"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/space/areatest"
)

// The daily work ends what is old in the area of the S3 door, and an area that fails does not stop the rest of the day.
func TestWalk_EndsByAgeInTheArea(t *testing.T) {
	w := newWorld(t)
	s := &areatest.Store{Now: w.clock.Now}
	one := w.copyOf()
	one.Spaces.Areas, one.Spaces.AreaBytes = s, func() int64 { return 1 << 30 }
	one.UploadsFor = func() time.Duration { return 7 * day }
	area := w.open(one.Spaces, w.owner).AreaWriter()
	require.NoError(t, area.SetRules(t.Context(), []space.Rule{{ID: "tmp", Prefix: "tmp/", Days: 2}}))
	for _, key := range []string{"tmp/a", "kept"} {
		_, _, err := area.Put(t.Context(), key, space.Head{}, strings.NewReader("x"), 1, false)
		require.NoError(t, err)
	}
	_, err := area.Begin(t.Context(), "never", space.Head{})
	require.NoError(t, err)
	there := func() int { return len(s.Keys("")) }
	require.Equal(t, 4, there())

	w.days(one, 1)
	require.Equal(t, 4, there())
	w.days(one, 2)
	require.Equal(t, 3, there())
	require.EqualValues(t, 1, one.counts["s3_objects_ended"].Load())
	w.days(one, 6)
	require.Equal(t, 2, there())
	require.EqualValues(t, 1, one.counts["s3_uploads_ended"].Load())

	s.Before = func(string, string) error { return errs.New("internal_error") }
	w.commit(w.owner, put("a.md", []byte("x")))
	w.clock.Add(day)
	require.Error(t, one.Walk(t.Context()))
	require.NotEmpty(t, w.state(w.owner).ByPath[domain.SearchFile], "the note is in the index all the same")
}
