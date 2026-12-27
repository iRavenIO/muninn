package domain

import "time"

// SharedRow is a shared space as its table has it.
type SharedRow struct {
	SharedSpace
	Description          string
	TemplateID           string // what it was made from, or empty
	CreatedBy            string
	CreatedAt, UpdatedAt time.Time
	// Making says that the space has no header yet: nobody reaches it.
	Making bool
	// Deleted says that nobody reaches it any more, HeaderRemoved that nothing in it can be read any more. The index
	// service removes the rest of its objects.
	Deleted, HeaderRemoved bool
}

// SharedRequest is what somebody asks a shared space to be; a field left nil stays as it is.
type SharedRequest struct {
	Version           int64 // of the row that was read, for a change
	Name, Description *string
	Everyone          *bool // with Read: who reads
	Read, Write       *[]string
	TemplateID        *string // only on making; nil is the default template for shared spaces
}

// ErrNameTaken is a name that another shared space has.
var ErrNameTaken = errorString("domain: the name is taken")

type errorString string

func (e errorString) Error() string { return string(e) }
