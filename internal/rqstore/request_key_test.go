package rqstore

import (
	"os"
	"testing"

	"github.com/iRavenIO/odin/pkg/once"
	"github.com/stretchr/testify/require"
)

// The migration holds the table as Odin's package wants it.
func TestRequestKeys_Migration(t *testing.T) {
	want, err := once.Tables("muninn_")
	require.NoError(t, err)
	b, err := os.ReadFile("../../migrations/0009_request_key.sql")
	require.NoError(t, err)
	require.Contains(t, string(b), want)
}
