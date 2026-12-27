package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
)

const (
	// CommitForm is the number of a commit's form (forms.txt). What is new in form 2 is that a commit of Muninn's own,
	// which brings a space to a version of its template, may hold more than MaxChanges. Every other commit is written
	// as form 1, which the release before reads.
	CommitForm = 2
	// ShortForm is the form of a commit of at most MaxChanges changes.
	ShortForm = 1
	// MaxChanges is the most changes one commit holds.
	MaxChanges = 100
	// MaxLongChanges is the most that a commit of Muninn's own holds: every file a space may hold, and the version.
	MaxLongChanges = 100_001
	// TimeForm is how a commit writes its moment.
	TimeForm = "2006-01-02T15:04:05.000Z"
)

// The changes of a commit.
const (
	OpPut      = "put"
	OpMove     = "move"
	OpDelete   = "delete"
	OpRestore  = "restore"
	OpPurge    = "purge"
	OpDrop     = "drop"
	OpTemplate = "template"
)

var (
	// ErrNewerForm is a stored commit or snapshot of a form this program does not know.
	ErrNewerForm = errors.New("domain: a form this version does not know")
	// ErrBadObject is a commit or snapshot that opens but does not say what one says.
	ErrBadObject = errors.New("domain: a commit or a snapshot does not read")
)

// Commit is one accepted change to a space.
type Commit struct {
	V       int     `json:"v"`
	Number  uint64  `json:"number"`
	At      string  `json:"at"`
	Author  string  `json:"author"`
	Writer  string  `json:"writer"`
	Idem    *Idem   `json:"idem,omitempty"`
	Changes []Entry `json:"changes"`
}

// Idem is what lets a repeated write find its first commit: the hashes of the caller's key and of what was asked.
type Idem struct {
	Key     string `json:"key"`
	Request string `json:"request"`
}

// Entry is one change as a commit records it. Which fields it has depends on Op.
type Entry struct {
	Op        string            `json:"op"`
	File      string            `json:"file,omitempty"`
	Path      string            `json:"path,omitempty"`
	Kind      string            `json:"kind,omitempty"`
	Version   int               `json:"version,omitempty"`
	Object    string            `json:"object,omitempty"`
	Size      int64             `json:"size,omitempty"`
	SHA256    string            `json:"sha256,omitempty"`
	MediaType string            `json:"media_type,omitempty"`
	Refs      []Ref             `json:"refs,omitempty"`
	Tags      []string          `json:"tags,omitempty"`
	Front     map[string]string `json:"front,omitempty"`
	Unread    []string          `json:"unread,omitempty"`
	// Said marks a restore that carries what the restored text of a note says, also when it says nothing.
	Said     bool   `json:"said,omitempty"`
	Versions []int  `json:"versions,omitempty"` // drop
	ID       string `json:"id,omitempty"`       // template
}

// bad keeps the two sentinels and is told to a caller as internal_error.
type bad struct{ kind error }

func (e bad) Error() string        { return e.kind.Error() }
func (e bad) Is(target error) bool { return target == e.kind }
func (e bad) Unwrap() error        { return errs.New("internal_error") }

// Strict reads exactly one JSON value into v and refuses what v has no field for.
func Strict(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil {
		return bad{ErrBadObject}
	}
	if _, err := d.Token(); err != io.EOF {
		return bad{ErrBadObject}
	}
	return nil
}

// CheckForm looks only at the number of the form, so that a newer one is told apart and never half read.
func CheckForm(b []byte, known int) error {
	var head struct {
		V int `json:"v"`
	}
	switch {
	case json.Unmarshal(b, &head) != nil || head.V < 1:
		return bad{ErrBadObject}
	case head.V > known:
		return bad{ErrNewerForm}
	}
	return nil
}

// most is how many changes a commit of its form may hold.
func (c Commit) most() int {
	if c.V > ShortForm && c.Author == "muninn" {
		return MaxLongChanges
	}
	return MaxChanges
}

// DecodeCommit reads the commit that is stored as number.
func DecodeCommit(b []byte, number uint64) (Commit, error) {
	var c Commit
	if err := CheckForm(b, CommitForm); err != nil {
		return c, err
	}
	if err := Strict(b, &c); err != nil {
		return c, err
	}
	if c.Number != number || c.Writer == "" || len(c.Changes) == 0 || len(c.Changes) > c.most() {
		return c, bad{ErrBadObject}
	}
	if _, err := time.Parse(TimeForm, c.At); err != nil {
		return c, bad{ErrBadObject}
	}
	return c, nil
}

// objectOf says whether name is the name of an object of a version of this file.
func objectOf(name, file string) bool {
	rest, ok := strings.CutPrefix(name, "v/"+file+"/")
	return ok && rest != "" && !strings.Contains(rest, "/")
}

// ValidFile says whether id has the form of a file's id.
func ValidFile(id string) bool { return ids.Valid(id, FilePrefix) }
