//go:build integration

package store

import "testing"

// A program that follows the feed ends with the same tree as the space after 1,000 mixed commits.
func TestFollowChanges_SameTreeAfter1000Commits(t *testing.T) {
	w, _ := real(t)
	sameTree(t, w, 1000, 100)
}
