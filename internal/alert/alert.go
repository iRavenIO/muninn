// Package alert tells the admin of what goes on until somebody looks at it, and of its end: once, or again after a while,
// whichever copy of a service finds it. An alert holds ids and numbers, and nothing that is in a space.
package alert

import (
	"context"
	"strconv"
	"time"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"
)

const (
	Raised  = "odin.muninn.alert.raised"
	Cleared = "odin.muninn.alert.cleared"

	// Once is told one time, and not again as long as it is raised within markLife.
	Once time.Duration = 0
	// Daily is for what people have to do something about.
	Daily = 24 * time.Hour

	// NotOpened begins the key of the alert of a space that has something and no header.
	NotOpened = "muninn.space.not_opened."

	// markLife is how long it is remembered that an alert was told, counted from its last raise.
	markLife = 30 * 24 * time.Hour
)

var muninn = queue.Actor{Kind: "internal", ID: "muninn"}

// Teller raises and clears alerts.
type Teller struct {
	Cache cache.Client
	Queue queue.Publisher
	Clock clock.Clock
}

func mark(key string) string { return cache.Key("muninn", "alert", key) }

// Raise tells that something is wrong, unless it was told less than again ago, and says whether it told it. When the
// cache does not say what was told, it is told: twice is better than never.
func (t Teller) Raise(ctx context.Context, key, severity string, again time.Duration, data map[string]any) bool {
	now := t.Clock.Now()
	at := now
	told := false
	if v, found, err := t.Cache.Get(ctx, mark(key)); err == nil && found {
		if ms, err := strconv.ParseInt(v, 10, 64); err == nil && !time.UnixMilli(ms).After(now) {
			told, at = true, time.UnixMilli(ms)
		}
	}
	if told && again != Once && now.Sub(at) >= again {
		told, at = false, now
	}
	if !told && t.publish(ctx, Raised, map[string]any{"key": key, "severity": severity, "data": data}) != nil {
		return false // the next raise tells it
	}
	if err := t.Cache.Set(ctx, mark(key), strconv.FormatInt(at.UnixMilli(), 10), markLife); err != nil {
		logx.Event(ctx, "muninn.alert.mark_not_written", logx.ErrorKind("cache"))
	}
	return !told
}

// Clear tells that it is over, if it was told.
func (t Teller) Clear(ctx context.Context, key string) {
	if _, found, err := t.Cache.GetDel(ctx, mark(key)); err == nil && found {
		_ = t.publish(ctx, Cleared, map[string]any{"key": key})
	}
}

func (t Teller) publish(ctx context.Context, subject string, data any) error {
	err := t.Queue.Publish(ctx, subject, muninn, data)
	if err != nil {
		logx.Event(ctx, "muninn.event.not_told", logx.ErrorKind("queue"))
	}
	return err
}
