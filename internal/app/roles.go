package app

import (
	"slices"

	"github.com/iRavenIO/odin/pkg/authz"
)

func init() {
	for role, permissions := range rolePermissions() {
		authz.RegisterRole(role, permissions...)
	}
}

// rolePermissions says which permissions each role has.
func rolePermissions() map[string][]string {
	reader := []string{"muninn.spaces.read", "muninn.shared.read"}
	developer := append(slices.Clone(reader), "muninn.shared.write")
	admin := append(slices.Clone(developer), "muninn.shared.manage", "muninn.config.write")
	owner := append(slices.Clone(admin), "muninn.content.read")
	return map[string][]string{"reader": reader, "developer": developer, "admin": admin, "owner": owner}
}
