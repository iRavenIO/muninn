package space

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Beside each removal of an object of a space stands what gives the right to it, so that nobody adds one that has only
// something missing to go by.
func TestEveryRemovalNamesItsProof(t *testing.T) {
	found := 0
	require.NoError(t, filepath.WalkDir("../..", func(name string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return err
		}
		b, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		lines := strings.Split(string(b), "\n")
		for i, line := range lines {
			if strings.Contains(line, "Objects.Delete(") {
				found++
				require.Contains(t, lines[i-1], "// Proof: ", "%s:%d", name, i+1)
			}
		}
		return nil
	}))
	require.Equal(t, 8, found, "read what is new, and count it here")
}
