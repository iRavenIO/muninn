package domain

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

func noteAt(path string) Step { return Step{Step: StepNote, Path: path, Text: "x"} }

func TestSteps_WrittenAndRead(t *testing.T) {
	steps := []Step{
		{Step: StepFolder, Path: "notes"},
		{Step: StepNote, Path: "notes/a.md", Text: "<b> & \u2028"},
		{Step: StepNote, Path: "notes/empty.md"},
		{Step: StepTable, Path: "data/main.db", Statements: []string{"CREATE TABLE t (a)"}},
		{Step: StepCollection, Path: "docs", Dimension: 3, Distance: "cosine"},
	}
	require.NoError(t, CheckSteps(steps))
	b, err := EncodeSteps(steps)
	require.NoError(t, err)
	var form []map[string]any
	require.NoError(t, json.Unmarshal([]byte(b), &form))
	// The form in which steps are stored.
	require.Equal(t, map[string]any{"step": "folder", "path": "notes"}, form[0])
	require.Equal(t, map[string]any{"step": "table", "path": "data/main.db", "statements": []any{"CREATE TABLE t (a)"}}, form[3])
	got, err := DecodeSteps(b)
	require.NoError(t, err)
	require.Equal(t, steps, got)

	none, err := EncodeSteps(nil)
	require.NoError(t, err)
	require.Equal(t, "[]", none)
}

// A step of a later release is not passed over by this one.
func TestSteps_OfAnotherForm_Refused(t *testing.T) {
	for _, bad := range []string{``, `{}`, `null`, `[{"step":"sql","path":"a.db","statements":["x"]}]`,
		`[{"step":"note","path":"a.md","unless":"SELECT 1"}]`, `[{"step":"drop","path":"a.db"}]`,
		`[{"step":"note","path":"../a.md"}]`, `[] []`} {
		_, err := DecodeSteps(bad)
		require.Error(t, err, bad)
		require.True(t, errs.Is(err, "internal_error"), bad)
	}
}

func TestCheckSteps_Refused(t *testing.T) {
	long := strings.Repeat("a", 256)
	for name, c := range map[string]struct {
		reason string
		steps  []Step
	}{
		"up":                         {"dot_part", []Step{noteAt("../a.md")}},
		"up in the middle":           {"dot_part", []Step{noteAt("a/../../b.md")}},
		"from the root":              {"empty", []Step{noteAt("/etc/a.md")}},
		"no path":                    {"empty", []Step{noteAt("")}},
		"reserved":                   {"reserved", []Step{noteAt(".muninn/a.md")}},
		"reserved in other letters":  {"reserved", []Step{noteAt(".Muninn/a.md")}},
		"control":                    {"control_character", []Step{noteAt("a\nb.md")}},
		"not text":                   {"not_utf8", []Step{noteAt("a\xff.md")}},
		"long part":                  {"part_too_long", []Step{noteAt(long + ".md")}},
		"long":                       {"too_long", []Step{noteAt(strings.Repeat("a/", 600) + "a.md")}},
		"in a collection":            {"inside_collection", []Step{noteAt("docs.vec/a.md")}},
		"folder that is reserved":    {"reserved", []Step{{Step: StepFolder, Path: ".muninn"}}},
		"folder up":                  {"dot_part", []Step{{Step: StepFolder, Path: ".."}}},
		"folder of a collection":     {"inside_collection", []Step{{Step: StepFolder, Path: "docs.vec"}}},
		"folder with its slash":      {"empty", []Step{{Step: StepFolder, Path: "docs/"}}},
		"folder too long":            {"too_long", []Step{{Step: StepFolder, Path: strings.Repeat("a/", 510) + "abcd"}}},
		"collection in another":      {"inside_collection", []Step{{Step: StepCollection, Path: "a.vec/b", Dimension: 3}}},
		"collection named as one":    {"inside_collection", []Step{{Step: StepCollection, Path: "a.vec", Dimension: 3}}},
		"collection too long":        {"part_too_long", []Step{{Step: StepCollection, Path: long[:253], Dimension: 3}}},
		"collection without room":    {"too_long", []Step{{Step: StepCollection, Path: strings.Repeat("a/", 490) + "a", Dimension: 3}}},
		"collection reserved":        {"reserved", []Step{{Step: StepCollection, Path: ".muninn/x", Dimension: 3}}},
		"no dimension":               {"dimension", []Step{{Step: StepCollection, Path: "a"}}},
		"large dimension":            {"dimension", []Step{{Step: StepCollection, Path: "a", Dimension: MaxDimension + 1}}},
		"dimension and embed":        {"dimension", []Step{{Step: StepCollection, Path: "a", Dimension: 3, Embed: true}}},
		"other distance":             {"distance", []Step{{Step: StepCollection, Path: "a", Dimension: 3, Distance: "far"}}},
		"a table called a note":      {"ending", []Step{noteAt("main.db")}},
		"a note called a table":      {"ending", []Step{{Step: StepTable, Path: "a.md", Statements: []string{"x"}}}},
		"table of nothing":           {"no_statements", []Step{{Step: StepTable, Path: "a.db"}}},
		"another step":               {"step", []Step{{Step: "drop", Path: "a.db"}}},
		"what is not of the step":    {"step", []Step{{Step: StepNote, Path: "a.md", Statements: []string{"x"}}}},
		"text of a folder":           {"step", []Step{{Step: StepFolder, Path: "a", Text: "x"}}},
		"twice":                      {"taken", []Step{noteAt("a.md"), noteAt("a.md")}},
		"twice in other letters":     {"taken", []Step{noteAt("A.md"), noteAt("a.md")}},
		"a file and a folder of it":  {"taken", []Step{noteAt("a.md"), {Step: StepFolder, Path: "a.md"}}},
		"a folder and a file of it":  {"taken", []Step{noteAt("a.md/b/c.md"), noteAt("A.md")}},
		"a folder twice":             {"taken", []Step{{Step: StepFolder, Path: "a"}, {Step: StepFolder, Path: "A"}}},
		"a collection and its files": {"taken", []Step{{Step: StepCollection, Path: "a", Dimension: 3}, {Step: StepCollection, Path: "A", Dimension: 3}}},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckSteps(c.steps)
			var e *errs.Error
			require.ErrorAs(t, err, &e)
			require.Equal(t, "invalid_request", e.Code)
			require.Equal(t, map[string]any{"step": len(c.steps) - 1, "reason": c.reason}, e.Details)
		})
	}
}

func TestCheckSteps_Bounds(t *testing.T) {
	many := func(n int) []Step {
		var out []Step
		for i := range n {
			out = append(out, noteAt(fmt.Sprintf("%d.md", i)))
		}
		return out
	}
	require.NoError(t, CheckSteps(nil))
	require.NoError(t, CheckSteps(many(MaxSteps)))
	require.Error(t, CheckSteps(many(MaxSteps+1)))

	statements := func(n int) []string { return strings.Split(strings.Repeat("x\n", n-1)+"x", "\n") }
	two := func(a, b int) []Step {
		return []Step{{Step: StepTable, Path: "a.db", Statements: statements(a)}, {Step: StepTable, Path: "b.db", Statements: statements(b)}}
	}
	require.NoError(t, CheckSteps(two(MaxStepStatements/2, MaxStepStatements/2)))
	require.Error(t, CheckSteps(two(MaxStepStatements/2, MaxStepStatements/2+1)))

	require.NoError(t, CheckSteps([]Step{{Step: StepNote, Path: "a.md", Text: strings.Repeat("x", MaxStepsBytes-1000)}}))
	require.Error(t, CheckSteps([]Step{{Step: StepNote, Path: "a.md", Text: strings.Repeat("x", MaxStepsBytes)}}))
	// What is counted is what is stored: a character can take six there.
	require.Error(t, CheckSteps([]Step{{Step: StepNote, Path: "a.md", Text: strings.Repeat("\x01", MaxStepsBytes/6)}}))
}

func TestStep_Target(t *testing.T) {
	require.Equal(t, "a.md", noteAt("a.md").Target())
	require.Equal(t, "a/b/.keep", Step{Step: StepFolder, Path: "a/b"}.Target())
	require.Equal(t, "a/b.vec/collection.json", Step{Step: StepCollection, Path: "a/b"}.Target())
}
