package space

import (
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

// A version that changes more files than one commit holds says so and changes nothing.
func TestMigrate_TooManyFiles_ItsOwnReason(t *testing.T) {
	w := newWorld(t, true)
	id, m := versioned(t, w)
	longest = 2
	defer func() { longest = domain.MaxLongChanges }()
	head := state(t, w.space()).Head
	steps := []domain.Step{{Step: domain.StepMove, From: "data", To: "db"}, {Step: domain.StepNote, Path: "x.md", Text: "x"}, {Step: domain.StepNote, Path: "y.md", Text: "y"}}
	_, err := Migrate(t.Context(), w.space(), domain.TemplateRef{ID: id, Version: 2}, steps, m.make)
	var e *errs.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, "too_many_files", e.Details["reason"])
	require.Equal(t, head, state(t, w.space()).Head)
}
