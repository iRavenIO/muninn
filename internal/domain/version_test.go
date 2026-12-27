package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNextVersion(t *testing.T) {
	v := []TemplateVersion{{Version: 1, State: VersionPast}, {Version: 2, State: VersionPast}, {Version: 3, State: VersionPast},
		{Version: 4, State: VersionPast, Corrects: 3}, {Version: 5, State: VersionActive, Corrects: 4}, {Version: 6, State: VersionDraft, Corrects: 5}}
	require.Equal(t, 1, NextVersion(v, 0, 5))
	require.Equal(t, 5, NextVersion(v, 2, 5), "the chain goes to the last")
	require.Equal(t, 5, NextVersion(v, 3, 5), "one that had the corrected version gets the correction")
	require.Equal(t, 3, NextVersion(v, 2, 3), "a correction that is not reached yet changes nothing")
	require.Zero(t, NextVersion(v, 5, 5))
}
