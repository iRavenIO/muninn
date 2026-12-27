package domain

import (
	"strings"
	"testing"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

func reason(t *testing.T, err error) any {
	t.Helper()
	if err == nil {
		return nil
	}
	var e *errs.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, "path_invalid", e.Code)
	return e.Details["reason"]
}

func TestPath_empty(t *testing.T) {
	for _, p := range []string{"", "a//b", "/a", "a/"} {
		require.Equal(t, "empty", reason(t, CheckPath(p, false)), p)
	}
}

func TestPath_too_long(t *testing.T) {
	long := strings.Repeat("a/", 512)[:1023] + "a"
	require.Len(t, long, 1024)
	require.Nil(t, reason(t, CheckPath(long, false)))
	require.Equal(t, "too_long", reason(t, CheckPath(long+"a", false)))
}

func TestPath_part_too_long(t *testing.T) {
	require.Nil(t, reason(t, CheckPath(strings.Repeat("a", 255), false)))
	require.Equal(t, "part_too_long", reason(t, CheckPath("x/"+strings.Repeat("a", 256), false)))
}

func TestPath_dot_part(t *testing.T) {
	for _, p := range []string{".", "..", "a/../b", "a/."} {
		require.Equal(t, "dot_part", reason(t, CheckPath(p, false)), p)
	}
	require.Nil(t, reason(t, CheckPath("..a/.b", false)))
}

func TestPath_control_character(t *testing.T) {
	for _, p := range []string{"a\x00", "a\nb", "a\tb", "a\x7f", "a\u0085"} {
		require.Equal(t, "control_character", reason(t, CheckPath(p, false)), "%q", p)
	}
}

func TestPath_reserved(t *testing.T) {
	for _, p := range []string{".muninn/a", ".Muninn/a"} {
		require.Equal(t, "reserved", reason(t, CheckPath(p, false)), p)
		require.Nil(t, reason(t, CheckPath(p, true)), p)
	}
}

func TestPath_not_utf8(t *testing.T) {
	require.Equal(t, "not_utf8", reason(t, CheckPath("a\xff", false)))
}

func TestPath_inside_collection(t *testing.T) {
	for _, p := range []string{"a.vec/x", "b/a.VEC/x/y"} {
		require.Equal(t, "inside_collection", reason(t, CheckPath(p, false)), p)
		require.Nil(t, reason(t, CheckPath(p, true)), p)
	}
	require.Nil(t, reason(t, CheckPath("a.vec", false)), "the name alone is a file like another")
}

func TestKindOf_Table(t *testing.T) {
	sqlite := "SQLite format 3\x00rest"
	for _, c := range []struct{ path, first, given, want string }{
		{"a.md", "x", "", "note"}, {"A.MD", "\x00", "", "note"}, {"a.md", "x", "blob", "blob"},
		{"a.db", sqlite, "", "table"}, {"a.sqlite", sqlite, "", "table"}, {"a.db", "nope", "", "blob"},
		{"a.txt", "héllo", "", "text"}, {"a.json", "{}", "", "text"}, {"a.go", "", "", "text"},
		{"a.txt", "a\x00b", "", "blob"}, {"a.csv", "\xff\xfe", "", "blob"},
		// The first 8 KB may end inside a letter.
		{"a.log", strings.Repeat("a", 8191) + "é", "", "text"},
		{"a.bin", "text", "", "blob"}, {"a", "text", "", "blob"}, {"x.vec/seg", "x", "", "vectors"},
		{"a.png", "x", "note", "note"}, {"a.png", "x", "vectors", "vectors"},
	} {
		require.Equal(t, c.want, KindOf(c.path, []byte(c.first), c.given), "%s %q %s", c.path, c.first[:min(len(c.first), 20)], c.given)
	}
}
