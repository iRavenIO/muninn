package domain

import (
	"os"
	"strconv"
	"testing"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/version"
	"github.com/stretchr/testify/require"
)

// The code reads a commit as this release writes it and as the one before did.
func TestForms_Commit(t *testing.T) {
	f, err := os.Open("../../forms.txt")
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	forms, err := version.ReadForms(f)
	require.NoError(t, err)
	require.Equal(t, CommitForm, forms["object.muninn.commit"])
	for n, changes := range map[int]int{1: 1, 2: 151} {
		b, err := os.ReadFile("../../testdata/forms/object.muninn.commit/" + strconv.Itoa(n) + ".json")
		require.NoError(t, err)
		c, err := DecodeCommit(b, uint64(n))
		require.NoError(t, err, n)
		require.Len(t, c.Changes, changes)
		// The long one is Muninn's alone, and of form 2 alone.
		if n == 2 {
			c.V = ShortForm
			require.Greater(t, len(c.Changes), c.most())
			c.V, c.Author = CommitForm, "user"
			require.Greater(t, len(c.Changes), c.most())
		}
	}
}

func TestSteps_Validate_SqlAndMoveOfOneFile_NextVersion(t *testing.T) {
	alter := func(p string) Step {
		return Step{Step: StepSQL, Path: p, Statements: []string{"CREATE TABLE IF NOT EXISTS t (a)"}}
	}
	move := Step{Step: StepMove, From: "data", To: "db"}
	for _, steps := range [][]Step{{move, alter("db/main.db")}, {move, alter("data/main.db")}, {alter("db/main.db"), move}, {alter("data/main.db"), move},
		{{Step: StepMove, From: "a.db", To: "b.db"}, alter("b.db")}} {
		var e *errs.Error
		require.ErrorAs(t, CheckSteps(steps), &e, "%+v", steps)
		require.Equal(t, "put this step into the next version", e.Details["message"], "%+v", steps)
	}
	require.NoError(t, CheckSteps([]Step{move, alter("other/main.db")}))
}
