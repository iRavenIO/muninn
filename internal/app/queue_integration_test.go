//go:build integration

package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

const events = "EVENTS"

// leaveNoEvents removes, when the test ends, the consumers that the services of the test made and the messages of its
// tenant. The consumers are durable: they stay when a service stops, as its next copy goes on with them, so nothing
// else takes them away. One that was there before belongs to somebody else and stays. Called before a service starts,
// it runs after all have stopped.
func leaveNoEvents(t *testing.T, address, tenant string) {
	t.Helper()
	require.NotEmpty(t, tenant)
	nc, err := nats.Connect(address)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	before := ourConsumers(t, js)
	// The stream may hold hundreds of thousands of messages of other runs: only those after this one are read.
	var from uint64 = 1
	if stream, err := js.Stream(t.Context(), events); err == nil {
		from = stream.CachedInfo().State.LastSeq + 1
	} else {
		require.ErrorIs(t, err, jetstream.ErrStreamNotFound)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for _, name := range ourConsumers(t, js) {
			if !slices.Contains(before, name) {
				require.NoError(t, js.DeleteConsumer(ctx, events, name))
			}
		}
		require.Equal(t, before, ourConsumers(t, js))
		stream, err := js.Stream(ctx, events)
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			return
		}
		require.NoError(t, err)
		for _, n := range messagesOf(ctx, t, stream, from, tenant) {
			if err := stream.DeleteMsg(ctx, n); err != nil {
				_, err = stream.GetMsg(ctx, n)
				require.ErrorIs(t, err, jetstream.ErrMsgNotFound)
			}
		}
		require.Empty(t, messagesOf(ctx, t, stream, from, tenant))
	})
}

func ourConsumers(t *testing.T, js jetstream.JetStream) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := js.Stream(ctx, events)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil
	}
	require.NoError(t, err)
	var out []string
	all := stream.ConsumerNames(ctx)
	for name := range all.Name() {
		if strings.HasPrefix(name, product+"-") {
			out = append(out, name)
		}
	}
	require.NoError(t, all.Err())
	slices.Sort(out)
	return out
}

// messagesOf reads the stream from a number up to its present end and gives the numbers of the messages of one tenant.
func messagesOf(ctx context.Context, t *testing.T, stream jetstream.Stream, from uint64, tenant string) (own []uint64) {
	t.Helper()
	info, err := stream.Info(ctx)
	require.NoError(t, err)
	// One by one and without a consumer, as that would stay for some minutes itself.
	for next := max(from, info.State.FirstSeq); next <= info.State.LastSeq; next++ {
		m, err := stream.GetMsg(ctx, next, jetstream.WithGetMsgSubject(">"))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			break
		}
		require.NoError(t, err)
		var envelope struct {
			Tenant string `json:"tenant"`
		}
		if json.Unmarshal(m.Data, &envelope) == nil && envelope.Tenant == tenant {
			own = append(own, m.Sequence)
		}
		next = m.Sequence // the next one at or after the number was given
	}
	return own
}
