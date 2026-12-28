package who

import (
	"testing"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

// A table that the container can never hold is a failure of the version, and a busy one is not.
func TestFailure_NeverFits(t *testing.T) {
	said := func(reason string) string {
		return failure(t.Context(), errs.New("store_unavailable", map[string]any{"reason": reason}))
	}
	require.Equal(t, "too_large", said("never_fits"))
	require.Empty(t, said("busy"))
}
