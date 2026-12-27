package sqlbox

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Only this package may reach SQLite: whoever opens a file beside it opens it without the bounds.
func TestOnlySqlboxImportsTheBinding(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	seen := 0
	require.NoError(t, filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || filepath.Ext(path) != ".go" {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, i := range f.Imports {
			name := strings.Trim(i.Path.Value, `"`)
			if !strings.Contains(name, "sqlite") {
				continue
			}
			seen++
			if filepath.Dir(path) != filepath.Join(root, "internal", "sqlbox") {
				t.Errorf("%s imports %s", path, name)
			}
		}
		return nil
	}))
	require.Positive(t, seen)
}
