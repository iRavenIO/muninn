package whotest

import (
	"context"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
)

// NobodyDeleted is the table of deleted users with nobody in it. It keeps nothing.
type NobodyDeleted struct{}

func (NobodyDeleted) Add(context.Context, string, time.Time) error { return nil }

func (NobodyDeleted) Due(context.Context, time.Time, int) ([]domain.DeletedUser, error) {
	return nil, nil
}

func (NobodyDeleted) Later(context.Context, string, int, time.Time, time.Time) error { return nil }

func (NobodyDeleted) Done(context.Context, string, time.Time) error { return nil }

func (NobodyDeleted) Again(context.Context, string, time.Time) error { return nil }

func (NobodyDeleted) Known(context.Context, string) (bool, error) { return false, nil }

func (NobodyDeleted) Waiting(context.Context) (int, time.Time, error) { return 0, time.Time{}, nil }
