package alert

import (
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

const key = "muninn.space.damaged.usr_1"

// Two copies find the same: it is told once, or again after the time that was asked for, and its end once.
func TestTeller(t *testing.T) {
	clk := testkit.Clock(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
	c, q := testkit.Cache(clk), testkit.Queue(ids.New("tnt"), clk)
	one, two := Teller{c, q, clk}, Teller{c, q, clk}
	one.Clear(t.Context(), key)
	require.Empty(t, q.Sent(Cleared), "nothing was raised")

	require.True(t, one.Raise(t.Context(), key, "critical", Once, map[string]any{"space": "usr_1"}))
	require.JSONEq(t, `{"key":"`+key+`","severity":"critical","data":{"space":"usr_1"}}`, string(q.Sent(Raised)[0].Data))
	for range 60 {
		clk.Add(24 * time.Hour)
		require.False(t, two.Raise(t.Context(), key, "critical", Once, nil))
	}
	require.Len(t, q.Sent(Raised), 1)
	two.Clear(t.Context(), key)
	one.Clear(t.Context(), key)
	require.JSONEq(t, `{"key":"`+key+`"}`, string(q.Sent(Cleared)[0].Data))
	require.Len(t, q.Sent(Cleared), 1)

	told := 0
	for range 100 {
		if two.Raise(t.Context(), key, "warning", time.Hour, nil) {
			told++
		}
		clk.Add(6 * time.Minute)
	}
	require.Equal(t, 10, told)
}

// It is not lost with the queue, and a cache that is away makes it told too often rather than never.
func TestTeller_WhenAStoreIsAway(t *testing.T) {
	clk := testkit.Clock(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
	c, q := testkit.Cache(clk), testkit.Queue(ids.New("tnt"), clk)
	a := Teller{c, q, clk}
	q.SetDown(true)
	require.False(t, a.Raise(t.Context(), key, "critical", Once, nil))
	q.SetDown(false)
	require.True(t, a.Raise(t.Context(), key, "critical", Once, nil))
	c.SetDown(true)
	require.True(t, a.Raise(t.Context(), key, "critical", Once, nil))
	require.Len(t, q.Sent(Raised), 2)
}
