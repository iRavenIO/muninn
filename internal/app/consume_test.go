package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// delivered is a message as the queue gives it, and remembers what became of it.
type delivered struct {
	jetstream.Msg
	body  []byte
	meta  jetstream.MsgMetadata
	ended string
	wait  time.Duration
}

func (d *delivered) Data() []byte                              { return d.body }
func (d *delivered) Metadata() (*jetstream.MsgMetadata, error) { return &d.meta, nil }
func (d *delivered) Ack() error                                { d.ended = "ack"; return nil }
func (d *delivered) Term() error                               { d.ended = "term"; return nil }
func (d *delivered) InProgress() error                         { return nil }
func (d *delivered) NakWithDelay(w time.Duration) error        { d.ended, d.wait = "left", w; return nil }

func TestListener_LeavesWhatIsForAnotherInstallation(t *testing.T) {
	var log bytes.Buffer
	logx.Setup(&log, "store", false)
	t.Cleanup(func() { logx.Setup(os.Stdout, "", false) })
	clk := testkit.Clock(time.Now())
	out := testkit.Queue("tnt_ours", clk)
	l := &listener{tenant: "tnt_ours", out: out, clock: clk}
	calls := 0
	var fails error
	take := func(body string, tries uint64, age time.Duration) *delivered {
		m := &delivered{body: []byte(body), meta: jetstream.MsgMetadata{NumDelivered: tries, Timestamp: clk.Now().Add(-age)}}
		l.handle(t.Context(), m, func(context.Context, queue.Message) error { calls++; return fails })
		return m
	}
	of := func(tenant string) string {
		b, err := json.Marshal(queue.Message{V: queue.Form, ID: "evt_1", Tenant: tenant, Data: json.RawMessage(`{"user":"usr_1"}`)})
		require.NoError(t, err)
		return string(b)
	}

	// Never ended, however old it is and however often it came.
	for tries := range uint64(1000) {
		m := take(of("tnt_theirs"), tries+1, 13*24*time.Hour)
		require.Equal(t, "left", m.ended)
		require.Positive(t, m.wait)
	}
	require.Zero(t, calls)
	require.Equal(t, 1, strings.Count(log.String(), "ODIN_QUEUE_URL"), "told once")
	require.NotContains(t, log.String(), "tnt_theirs")

	require.Equal(t, "ack", take(of("tnt_ours"), 1, 0).ended)
	require.Equal(t, 1, calls)
	for _, broken := range []string{"{", `{"v":1}`, `{"v":9,"tenant":"tnt_ours"}`} {
		require.Equal(t, "term", take(broken, 1, 0).ended, broken)
	}
	fails = errors.New("a store is away")
	require.Equal(t, "left", take(of("tnt_ours"), 1, 0).ended)
	require.Equal(t, "left", take(of("tnt_ours"), 2, 48*time.Hour).ended, "it waited two days for its first tries")
	require.Empty(t, out.Sent("odin.muninn.alert.raised"))
	require.Equal(t, "term", take(of("tnt_ours"), 200, 48*time.Hour).ended)
	require.Len(t, out.Sent("odin.muninn.alert.raised"), 1)
}
