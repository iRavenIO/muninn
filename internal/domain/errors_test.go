package domain

import (
	"testing"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

// The table of the codes and their status, written out here and not read from the code.
func TestCodes_MatchSpec(t *testing.T) {
	for code, status := range map[string]int{
		"version_conflict": 409, "space_not_found": 404, "file_not_found": 404, "space_full": 413, "segments_full": 413, "file_too_large": 413,
		"path_invalid": 400, "sql_refused": 400, "sql_timeout": 408, "dimension_mismatch": 400, "embed_unavailable": 409,
		"changes_gone": 410, "consent_needed": 403, "content_closed": 403, "key_service_unavailable": 503, "store_unavailable": 503,
	} {
		require.Equal(t, status, errs.New(code).Status, code)
	}
}
