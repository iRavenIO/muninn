package domain

import "time"

// DeletedUser is a user of whom Heimdall said that they were deleted, and whose space and requests still have to go.
type DeletedUser struct {
	ID    string
	Tries int       // that failed
	Since time.Time // when Muninn was told
}
