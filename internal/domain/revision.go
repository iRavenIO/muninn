package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// Revision names what a version of a template holds: its steps as they are stored, and which version it corrects. It is
// computed, so it is the same on every copy, and a writer can say which one it has read.
func Revision(stored string, corrects int) string {
	sum := sha256.Sum256([]byte(strconv.Itoa(corrects) + "\n" + stored))
	return hex.EncodeToString(sum[:8])
}

// RevisionOf is Revision of steps that are not yet written.
func RevisionOf(steps []Step, corrects int) (string, error) {
	text, err := EncodeSteps(steps)
	return Revision(text, corrects), err
}
