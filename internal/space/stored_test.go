package space

import (
	"encoding/json"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// Steps that were stored before the rules for how a statement is written are read, and a new space is made from them.
func TestStoredSteps_OfOlderRules_Read(t *testing.T) {
	for name, statement := range map[string]string{
		"a letter outside ASCII":  "CREATE TABLE c (pr\u00e9nom TEXT)",
		"in a comment":            "CREATE TABLE c (name TEXT) -- pr\u00e9nom",
		"a column like its table": "INSERT INTO tag(tag) VALUES ('a')",
	} {
		steps := []domain.Step{{Step: domain.StepTable, Path: "a.db", Statements: []string{"CREATE TABLE tag (tag TEXT)", statement}}}
		b, err := json.Marshal(steps)
		require.NoError(t, err)
		read, err := domain.DecodeSteps(string(b))
		require.NoError(t, err, name)
		w, m := newWorld(t, true), &maker{}
		made, err := Migrate(t.Context(), w.space(), domain.TemplateRef{ID: ids.New("tpl"), Version: 1}, read, m.make)
		require.NoError(t, err, name)
		require.True(t, made, name)
		require.NotNil(t, state(t, w.space()).At("a.db"), name)
	}
}
