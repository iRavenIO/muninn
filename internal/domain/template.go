package domain

import (
	"bytes"
	"encoding/json"
	"io"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
)

// The steps of a template's version that this release knows: each makes something new.
const (
	StepNote       = "note"
	StepTable      = "table"
	StepCollection = "collection"
	StepFolder     = "folder"
	// The two that change what a space has. Version 1 has neither: there is nothing to change yet.
	StepSQL  = "sql"
	StepMove = "move"
)

// The bounds of one version.
const (
	MaxSteps          = 50
	MaxStepStatements = 100
	MaxStepsBytes     = 1 << 20 // as they are stored
	MaxDimension      = 4096    // of the vectors of a collection
)

// The states of a version. New spaces start from the active one.
const (
	VersionDraft   = "draft"
	VersionWaiting = "waiting"
	VersionActive  = "active"
	VersionPast    = "past"
)

// Whose spaces a template is for.
const (
	ForUser   = "user"
	ForShared = "shared"
)

// Distances are how far two vectors of a collection may be measured; the first is the usual one.
func Distances() []string { return []string{"cosine", "dot", "l2"} }

// Step is one step of a version. Only the fields of its kind are set.
type Step struct {
	Step string `json:"step"`
	Path string `json:"path,omitempty"`
	// Text is a note's.
	Text string `json:"text,omitempty"`
	// Statements make a table.
	Statements []string `json:"statements,omitempty"`
	// A collection has a dimension, or takes the one of the installation's embedding name.
	Embed bool `json:"embed,omitempty"`
	// EmbedName is that name, whose dimension was learned when the version was stored: so that a space is made without
	// a call. No request sets it.
	EmbedName string `json:"embed_name,omitempty"`
	Dimension int    `json:"dimension,omitempty"`
	Distance  string `json:"distance,omitempty"`
	// Unless is an sql step's: one statement that only reads. Where it gives a row, the statements are not run.
	Unless string `json:"unless,omitempty"`
	// A move gives a file or a folder a new path.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// Target is the path of the file that the step makes.
func (s Step) Target() string {
	switch s.Step {
	case StepFolder:
		return s.Path + "/.keep"
	case StepCollection:
		return s.Path + CollectionEnding + "/" + CollectionFile
	}
	return s.Path
}

// Template is a template as its table has it.
type Template struct {
	ID, Name, For string
	Default       bool
	Version       int64 // of the row, for a change
	// Used says that a space was made from it, or was about to be. It stays so.
	Used                 bool
	CreatedAt, UpdatedAt time.Time
	Versions             []TemplateVersion
}

// TemplateVersion is one version of a template. It never changes once it is active. Steps is set only where they are
// asked for.
type TemplateVersion struct {
	Version                  int
	State, MadeBy            string
	MadeAt, ActivatedAt      time.Time
	SpacesDone, SpacesFailed int64
	Steps                    []Step
	// Corrects is the version before this one, when this one takes its place for the spaces that have not had it.
	Corrects int
	// Revision is Revision of Steps and Corrects.
	Revision string
}

// NextVersion gives the version that a space which has reached one is brought to next, on the way to the version to,
// and 0 when there is none. It is the one after, or, where that one is corrected by a published version that is not
// past to, the last of its corrections.
func NextVersion(versions []TemplateVersion, reached, to int) int {
	n := reached + 1
	if n > to {
		return 0
	}
	for again := true; again; {
		again = false
		for _, v := range versions {
			if v.Corrects == n && v.State != VersionDraft && v.Version > n && v.Version <= to {
				n, again = v.Version, true
				break
			}
		}
	}
	return n
}

// TemplateStart is what a new space starts from: a template and its newest active version.
type TemplateStart struct {
	TemplateRef
	Used bool
}

// MaxTemplates is how many templates an installation has. They are made by hand.
const MaxTemplates = 100

// MaxShared is how many shared spaces that are not removed an installation has. They are made by hand, and a listing
// reads no more.
const MaxShared = 1000

// ErrTooMany is a template past MaxTemplates, or a shared space past MaxShared.
var ErrTooMany = errorString("domain: there are too many")

// TemplateRequest is what somebody asks a template to be; a field left nil stays as it is.
type TemplateRequest struct {
	Version int64 // of the row that was read, for a change
	Name    *string
	Default *bool
	For     string // only on making
	Steps   []Step // only on making
}

// StepError is a step that is refused. Its reason is a fixed word: what the step holds is not repeated.
func StepError(step int, reason string) *errs.Error {
	return errs.New("invalid_request", map[string]any{"step": step, "reason": reason})
}

// CheckSteps holds the steps of a version to their rules, but for what a table's statements do: that is said by
// running them. It is asked when a version is stored and again before it is run on a space.
func CheckSteps(steps []Step) error { return checkSteps(steps, true) }

// CheckStored is CheckSteps of a version that is stored: without the rules for how a statement is written, which may
// be newer than it. What must hold when it runs is held by the authorizer.
func CheckStored(steps []Step) error { return checkSteps(steps, false) }

func checkSteps(steps []Step, written bool) error {
	if len(steps) > MaxSteps {
		return errs.New("invalid_request", map[string]any{"field": "items", "reason": "too_many", "max": MaxSteps})
	}
	statements := 0
	files := map[string]bool{}   // what is made, in small letters
	folders := map[string]bool{} // what lies above it
	changed := map[string]bool{} // what an sql step or a move touches
	for i, s := range steps {
		if err := checkStep(i, s, written); err != nil {
			return err
		}
		if statements += len(s.Statements); statements > MaxStepStatements {
			return StepError(i, "too_many_statements")
		}
		switch s.Step {
		case StepSQL:
			// A file is made or moved in one version and altered in another: all of a version is one commit.
			p := strings.ToLower(s.Path)
			if files[p] {
				return StepError(i, "taken")
			}
			for other := range changed {
				if at, is := strings.CutPrefix(other, "move "); is && under(p, at) {
					return nextVersion(i)
				}
			}
			changed["sql "+p] = true
			continue
		case StepMove:
			from, to := strings.ToLower(s.From), strings.ToLower(s.To)
			for other := range files {
				if under(other, from) || under(other, to) {
					return StepError(i, "taken")
				}
			}
			for other := range changed {
				what, p, _ := strings.Cut(other, " ")
				if what == "sql" && (under(p, from) || under(p, to)) {
					return nextVersion(i)
				}
				if under(p, from) || under(p, to) || under(from, p) {
					return StepError(i, "taken")
				}
			}
			changed["move "+from], changed["move "+to] = true, true
			continue
		}
		target := strings.ToLower(s.Target())
		if files[target] || folders[target] || changed["sql "+target] || changed["move "+target] {
			return StepError(i, "taken")
		}
		for at := range target {
			if target[at] == '/' && files[target[:at]] {
				return StepError(i, "taken")
			}
		}
		files[target] = true
		for at := range target {
			if target[at] == '/' {
				folders[target[:at]] = true
			}
		}
	}
	_, err := EncodeSteps(steps)
	return err
}

// nextVersion refuses a step that alters a file which the same version moves: every change of a version is one commit,
// planned on the space as it was.
func nextVersion(i int) *errs.Error {
	e := StepError(i, "moved_in_this_version")
	e.Details["message"] = "put this step into the next version"
	return e
}

// under says whether path is at or below folder.
func under(path, folder string) bool { return path == folder || strings.HasPrefix(path, folder+"/") }

// written says that the step is being saved or published: the rules for how its statements are written hold then, and
// never for a stored one that is read.
func checkStep(i int, s Step, written bool) error {
	checked := []string{s.Path}
	want := Step{Step: s.Step, Path: s.Path}
	why := ""
	ending := strings.ToLower(path.Ext(s.Path))
	switch s.Step {
	case StepNote:
		want.Text = s.Text
		// A file that is stored as a note and is called something else would be taken for that.
		if ending != ".md" {
			why = "ending"
		}
	case StepTable:
		want.Statements = s.Statements
		switch {
		case ending != ".db" && ending != ".sqlite":
			why = "ending"
		case len(s.Statements) == 0:
			why = "no_statements"
		}
		for n, text := range s.Statements {
			if reason := odd(text); written && reason != "" && why == "" {
				e := StepError(i, reason)
				e.Details["statement"] = n
				return e
			}
		}
	case StepFolder:
		checked = append(checked, s.Target())
	case StepCollection:
		want.Embed, want.EmbedName, want.Dimension, want.Distance = s.Embed, s.EmbedName, s.Dimension, s.Distance
		// Nothing lies in a collection but what it is made of, another collection included.
		checked = append(checked, s.Path+"/x")
		switch {
		case (s.Embed && s.EmbedName == "") != (s.Dimension == 0) || s.EmbedName != "" && !s.Embed || s.Dimension < 0 || s.Dimension > MaxDimension:
			why = "dimension"
		case s.Distance != "" && !slices.Contains(Distances(), s.Distance):
			why = "distance"
		}
	case StepSQL:
		want.Statements, want.Unless = s.Statements, s.Unless
		if reason := odd(s.Unless); written && reason != "" {
			return StepError(i, reason)
		}
		switch {
		case ending != ".db" && ending != ".sqlite":
			why = "ending"
		case len(s.Statements) == 0:
			why = "no_statements"
		}
		check := statementKind
		if written {
			check = CheckStatement
		}
		for n, text := range s.Statements {
			reason, again := check(text)
			if reason == "" && !again && s.Unless == "" {
				reason = "needs_unless"
			}
			if reason != "" && why == "" {
				e := StepError(i, reason)
				e.Details["statement"] = n
				return e
			}
		}
	case StepMove:
		want = Step{Step: s.Step, From: s.From, To: s.To}
		checked = []string{s.From, s.To}
		from, to := strings.ToLower(s.From), strings.ToLower(s.To)
		if under(from, to) || under(to, from) {
			why = "same"
		}
	default:
		return StepError(i, "step")
	}
	for _, p := range checked {
		if s.Step == StepMove && under(strings.ToLower(p), strings.TrimSuffix(Reserved, "/")) {
			return StepError(i, "reserved")
		}
		if err := CheckPath(p, false); err != nil {
			return pathFault(i, err)
		}
	}
	if s.Step == StepCollection {
		// The names in the folder are Muninn's to write, and they have to fit.
		if err := CheckCollection(s.Path); err != nil {
			return pathFault(i, err)
		}
	}
	if !same(s, want) {
		return StepError(i, "step")
	}
	if why != "" {
		return StepError(i, why)
	}
	return nil
}

func pathFault(i int, err error) error {
	reason := "path"
	if e, ok := err.(*errs.Error); ok {
		if r, ok := e.Details["reason"].(string); ok {
			reason = r
		}
	}
	return StepError(i, reason)
}

func same(a, b Step) bool {
	return a.Text == b.Text && len(a.Statements) == len(b.Statements) && a.Embed == b.Embed && a.EmbedName == b.EmbedName && a.Dimension == b.Dimension &&
		a.Distance == b.Distance && a.Unless == b.Unless && a.From == b.From && a.To == b.To && a.Path == b.Path
}

// EncodeSteps writes the steps as they are stored.
func EncodeSteps(steps []Step) (string, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(append([]Step{}, steps...)); err != nil {
		return "", err
	}
	if b.Len() > MaxStepsBytes {
		return "", errs.New("invalid_request", map[string]any{"field": "items", "reason": "too_large", "max_bytes": MaxStepsBytes})
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// DecodeSteps reads stored steps. Those of a form that this release does not know, or that break a rule, are not
// passed over: a space made without them would be another one than was meant.
func DecodeSteps(s string) ([]Step, error) {
	d := json.NewDecoder(strings.NewReader(s))
	d.DisallowUnknownFields()
	var out []Step
	if err := d.Decode(&out); err != nil || out == nil {
		return nil, errs.New("internal_error")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errs.New("internal_error")
	}
	if CheckStored(out) != nil {
		return nil, errs.New("internal_error")
	}
	return out, nil
}
