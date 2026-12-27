package domain

import "time"

// Numbers are what is said of a space without its content.
type Numbers struct {
	Files     int        `json:"files"` // those that are not in the trash
	Bytes     int64      `json:"bytes"`
	ChangedAt *time.Time `json:"changed_at"` // nil while nothing was written
}

// Numbers counts them.
func (s *State) Numbers() Numbers {
	n := Numbers{Bytes: s.Bytes}
	var changed time.Time
	for _, f := range s.Files {
		if Own(f.Path) {
			continue
		}
		if f.DeletedAt == nil {
			n.Files++
		} else if f.DeletedAt.After(changed) {
			changed = *f.DeletedAt
		}
		if at := f.Versions[len(f.Versions)-1].At; at.After(changed) {
			changed = at
		}
	}
	if !changed.IsZero() {
		at := changed.UTC()
		n.ChangedAt = &at
	}
	return n
}
