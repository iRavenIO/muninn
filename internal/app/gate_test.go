package app

import (
	"testing"

	root "github.com/iRavenIO/muninn"
	"github.com/stretchr/testify/require"
)

// Until the settings have been read, nobody knows what the installation allows its members: the default is not it.
func TestMembersAccess_UnreadSettings_Closed(t *testing.T) {
	p := &program{service: "store", settings: root.Settings()}
	gate, keys := p.gate(nil)
	defer keys.Close()
	require.False(t, p.settings.Ready())
	require.Empty(t, gate.MembersAccess())
}
