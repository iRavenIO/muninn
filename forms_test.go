package muninn

import (
	"encoding/json"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/version/formstest"
)

func TestFormsFile_MatchesCode(t *testing.T) {
	formstest.Check(t, ".", map[string]formstest.Form{
		"object.muninn.encrypted":    {Number: seal.ObjectForm},
		"object.muninn.space_header": {Number: space.HeaderForm},
		"seal.muninn.space_key":      {Number: seal.KeyForm},
		"object.muninn.commit": {Number: domain.CommitForm, Read: readCommit, Write: writeAny,
			// Form 2 is a commit that is too long for form 1. TestPublish_WhileUpgrading_Refused in internal/store holds
			// that none is written while the release before may run.
			Wider: true},
		"object.muninn.snapshot":      {Number: space.SnapshotForm},
		"object.muninn.access_record": {Number: who.RecordForm},
		"object.muninn.collection":    {Number: vec.Form},
		"object.muninn.search_index":  {Number: search.Form},
		"object.muninn.area_head":     {Number: space.HeadForm},
	})
}

func readCommit(b []byte) (any, error) {
	var c struct {
		Number uint64 `json:"number"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return domain.DecodeCommit(b, c.Number)
}

func writeAny(v any, _ bool) ([]byte, error) { return json.Marshal(v) }
