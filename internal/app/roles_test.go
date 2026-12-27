package app

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// By default only the owner reads a user's content.
func TestRoles_OnlyTheOwnerReadsContent(t *testing.T) {
	for role, permissions := range rolePermissions() {
		if role == "owner" {
			require.Contains(t, permissions, "muninn.content.read")
		} else {
			require.NotContains(t, permissions, "muninn.content.read", role)
		}
	}
	require.NotContains(t, rolePermissions()["reader"], "muninn.shared.write")
	require.NotContains(t, rolePermissions()["developer"], "muninn.shared.manage")
	for role, may := range map[string]bool{"owner": true, "admin": true, "developer": false, "reader": false} {
		require.Equal(t, may, slices.Contains(rolePermissions()[role], "muninn.config.write"), role)
	}
}
