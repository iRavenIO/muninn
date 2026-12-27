package domain

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
)

// The sections of the safe. What is checked here needs no space and no template;
// whether the folder, the table and the columns are there is the gate's to say.

const (
	ViewPrefix  = "viw"
	GroupPrefix = "grp"
	// MaxViews is how many sections an installation has.
	MaxViews = 30
)

// The kinds of a section.
const (
	ViewNotes  = "notes"
	ViewTable  = "table"
	ViewForm   = "form"
	ViewMemory = "memory"
	ViewFiles  = "files"
)

// Texts is one text in several languages.
type Texts map[string]string

// ViewRow is the row of a form: the first one, or the one with this key.
type ViewRow struct {
	Key *string
}

// MarshalJSON writes "first" or {"key": ...}.
func (r ViewRow) MarshalJSON() ([]byte, error) {
	if r.Key == nil {
		return []byte(`"first"`), nil
	}
	return json.Marshal(map[string]string{"key": *r.Key})
}

// UnmarshalJSON reads what MarshalJSON writes.
func (r *ViewRow) UnmarshalJSON(b []byte) error {
	var word string
	if json.Unmarshal(b, &word) == nil && word == "first" {
		r.Key = nil
		return nil
	}
	var o struct {
		Key *string `json:"key"`
	}
	if err := strict(b, &o); err != nil || o.Key == nil {
		return ViewError("source.row", "not_a_row")
	}
	r.Key = o.Key
	return nil
}

// ViewSource is what a section shows.
type ViewSource struct {
	Space  string   `json:"space,omitempty"`
	Folder string   `json:"folder,omitempty"`
	File   string   `json:"file,omitempty"`
	Table  string   `json:"table,omitempty"`
	Row    *ViewRow `json:"row,omitempty"`
}

// ViewChoice is one value of a choice.
type ViewChoice struct {
	Value string `json:"value"`
	Label Texts  `json:"label"`
}

// ViewColumn is one column of a table or a form.
type ViewColumn struct {
	Name     string       `json:"name"`
	Label    Texts        `json:"label"`
	Input    string       `json:"input"`
	Required bool         `json:"required,omitempty"`
	ReadOnly bool         `json:"read_only,omitempty"`
	InList   bool         `json:"in_list,omitempty"`
	Choices  []ViewChoice `json:"choices,omitempty"`
}

// ViewSort is a word for notes, and a column and a direction for a table.
type ViewSort struct {
	By          string
	Column, Dir string
}

// MarshalJSON writes the form that was read.
func (s ViewSort) MarshalJSON() ([]byte, error) {
	if s.By != "" {
		return json.Marshal(s.By)
	}
	return json.Marshal(map[string]string{"column": s.Column, "dir": s.Dir})
}

// UnmarshalJSON reads either form.
func (s *ViewSort) UnmarshalJSON(b []byte) error {
	*s = ViewSort{}
	if json.Unmarshal(b, &s.By) == nil {
		if s.By == "" {
			return ViewError("config.sort", "not_a_sort")
		}
		return nil
	}
	var o struct {
		Column string `json:"column"`
		Dir    string `json:"dir"`
	}
	if err := strict(b, &o); err != nil {
		return ViewError("config.sort", "not_a_sort")
	}
	s.Column, s.Dir = o.Column, o.Dir
	return nil
}

// ViewConfig is the kind's own settings; each field belongs to some kinds.
type ViewConfig struct {
	Sort       *ViewSort        `json:"sort,omitempty"`
	Subfolders *bool            `json:"subfolders,omitempty"`
	Starter    *string          `json:"starter,omitempty"`
	Types      []string         `json:"types,omitempty"`
	MaxMB      *int             `json:"max_mb,omitempty"`
	Columns    []ViewColumn     `json:"columns,omitempty"`
	Key        *string          `json:"key,omitempty"`
	PageSize   *int             `json:"page_size,omitempty"`
	Kinds      []string         `json:"kinds,omitempty"`
	Labels     map[string]Texts `json:"labels,omitempty"`
	GroupBy    *string          `json:"group_by,omitempty"`
	CanAdd     *bool            `json:"can_add,omitempty"`
}

// View is one section. Without Everyone it is for the groups of Groups, and for nobody when that is empty.
type View struct {
	ID                   string
	Position             int
	Title, Description   Texts
	Icon, Kind           string
	Source               ViewSource
	Config               ViewConfig
	Everyone             bool
	Groups               []string
	CanEdit, Enabled     bool
	MinTemplateVersion   int
	Version              int64
	CreatedAt, UpdatedAt time.Time
}

// VisibleTo says whether a user of these groups may see the section.
func (v View) VisibleTo(groups []string) bool {
	return v.Everyone || slices.ContainsFunc(v.Groups, func(g string) bool { return slices.Contains(groups, g) })
}

// ViewError is 400 invalid_request with the field and a fixed word.
func ViewError(field, reason string) *errs.Error {
	return errs.New("invalid_request", map[string]any{"field": field, "reason": reason})
}

// strict reads one JSON value and refuses a field that is not known.
func strict(b []byte, into any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// DecodeView reads the source or the config that a request or a row holds.
func DecodeView(field string, b []byte, into any) error {
	err := strict(b, into)
	if err == nil {
		return nil
	}
	if e, ok := err.(*errs.Error); ok {
		return e
	}
	return ViewError(field, "not_in_the_form")
}

var (
	languageForm = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{1,8})*$`)
	iconForm     = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	kindWordForm = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	mediaForm    = regexp.MustCompile(`^[a-z0-9.+-]+/([a-z0-9.+-]+|\*)$`)
	inputs       = []string{"text", "long_text", "number", "money", "date", "time", "date_time", "yes_no", "choice",
		"many_choices", "email", "phone", "link", "file"}
)

const (
	maxText    = 500
	maxName    = 200
	maxStarter = 20000
)

func checkTexts(field string, t Texts) error {
	for lang, text := range t {
		if !languageForm.MatchString(lang) {
			return ViewError(field, "not_a_language")
		}
		if !utf8.ValidString(text) || utf8.RuneCountInString(text) > maxText ||
			strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' }) {
			return ViewError(field+"."+lang, "not_a_text")
		}
	}
	return nil
}

func name(s string) bool {
	return s != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= maxName && !strings.ContainsFunc(s, unicode.IsControl)
}

// sourceFields and configFields say which field belongs to which kind.
var (
	sourceFields = map[string][]string{ViewNotes: {"space", "folder"}, ViewFiles: {"space", "folder"},
		ViewTable: {"space", "file", "table"}, ViewForm: {"space", "file", "table", "row"}, ViewMemory: {}}
	configFields = map[string][]string{ViewNotes: {"sort", "subfolders", "starter"}, ViewFiles: {"types", "max_mb", "subfolders"},
		ViewTable: {"columns", "sort", "page_size", "key"}, ViewForm: {"columns", "key"},
		ViewMemory: {"kinds", "labels", "group_by", "can_add"}}
)

// belongs refuses a field of v that is not one of allowed. Fields that are not set are not written.
func belongs(prefix string, v any, allowed []string) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var set map[string]json.RawMessage
	if err := json.Unmarshal(b, &set); err != nil {
		return err
	}
	var wrong []string
	for k := range set {
		if !slices.Contains(allowed, k) {
			wrong = append(wrong, k)
		}
	}
	if len(wrong) > 0 {
		return ViewError(prefix+"."+slices.Min(wrong), "not_of_this_kind")
	}
	return nil
}

// CheckView holds a section to its rules. language is the installation's default, which the title must have.
func CheckView(v View, language string) error {
	allowed, known := sourceFields[v.Kind]
	if !known {
		return ViewError("kind", "unknown_kind")
	}
	for _, f := range []struct {
		field string
		t     Texts
	}{{"title", v.Title}, {"description", v.Description}} {
		if err := checkTexts(f.field, f.t); err != nil {
			return err
		}
	}
	if strings.TrimSpace(v.Title[language]) == "" {
		return ViewError("title."+language, "missing")
	}
	switch {
	case !iconForm.MatchString(v.Icon):
		return ViewError("icon", "not_a_name")
	case v.MinTemplateVersion < 1:
		return ViewError("min_template_version", "out_of_range")
	case len(v.Groups) > 100 || slices.ContainsFunc(v.Groups, func(g string) bool { return !ids.Valid(g, GroupPrefix) }):
		return ViewError("visible_to", "not_a_group")
	}
	if err := belongs("source", v.Source, allowed); err != nil {
		return err
	}
	if err := belongs("config", v.Config, configFields[v.Kind]); err != nil {
		return err
	}
	if s := v.Source.Space; s != "" && !ids.Valid(s, SpacePrefix) {
		return ViewError("source.space", "not_a_space")
	}
	switch v.Kind {
	case ViewNotes, ViewFiles:
		return checkFolderView(v)
	case ViewTable, ViewForm:
		return checkTableView(v)
	}
	return checkMemoryView(v.Config)
}

func checkFolderView(v View) error {
	f, c := v.Source.Folder, v.Config
	switch {
	case f == "":
		return ViewError("source.folder", "missing")
	case CheckPath(f, false) != nil || strings.HasPrefix(strings.ToLower(f)+"/", Reserved) || InCollection(f+"/x"):
		return ViewError("source.folder", "not_a_folder")
	case c.Sort != nil && c.Sort.By != "name" && c.Sort.By != "changed":
		return ViewError("config.sort", "not_a_sort")
	case c.Starter != nil && (!utf8.ValidString(*c.Starter) || len(*c.Starter) > maxStarter):
		return ViewError("config.starter", "too_long")
	case c.MaxMB != nil && (*c.MaxMB < 1 || *c.MaxMB > 1024):
		return ViewError("config.max_mb", "out_of_range")
	case len(c.Types) > 50 || slices.ContainsFunc(c.Types, func(t string) bool { return !mediaForm.MatchString(t) }):
		return ViewError("config.types", "not_a_type")
	}
	return nil
}

func checkTableView(v View) error {
	s, c := v.Source, v.Config
	switch {
	case s.File == "":
		return ViewError("source.file", "missing")
	case !name(s.Table):
		return ViewError("source.table", "missing")
	case v.Kind == ViewForm && s.Row == nil:
		return ViewError("source.row", "missing")
	case len(c.Columns) == 0:
		return ViewError("config.columns", "missing")
	case len(c.Columns) > 100:
		return ViewError("config.columns", "too_many")
	case c.Key != nil && !name(*c.Key):
		return ViewError("config.key", "not_a_name")
	case c.PageSize != nil && (*c.PageSize < 1 || *c.PageSize > 500):
		return ViewError("config.page_size", "out_of_range")
	case c.Sort != nil && (c.Sort.By != "" || !name(c.Sort.Column) || c.Sort.Dir != "asc" && c.Sort.Dir != "desc"):
		return ViewError("config.sort", "not_a_sort")
	}
	seen := map[string]bool{}
	for i, col := range c.Columns {
		at := "config.columns." + strconv.Itoa(i)
		switch {
		case !name(col.Name) || seen[col.Name]:
			return ViewError(at+".name", "not_a_name")
		case !slices.Contains(inputs, col.Input):
			return ViewError(at+".input", "unknown_input")
		case len(col.Label) == 0:
			return ViewError(at+".label", "missing")
		}
		seen[col.Name] = true
		if err := checkTexts(at+".label", col.Label); err != nil {
			return err
		}
		choice := col.Input == "choice" || col.Input == "many_choices"
		if choice == (len(col.Choices) == 0) || len(col.Choices) > 200 {
			return ViewError(at+".choices", "not_the_choices")
		}
		for _, o := range col.Choices {
			if o.Value == "" || len(o.Value) > maxText || len(o.Label) == 0 || checkTexts(at, o.Label) != nil {
				return ViewError(at+".choices", "not_the_choices")
			}
		}
	}
	return nil
}

func checkMemoryView(c ViewConfig) error {
	word := func(k string) bool { return kindWordForm.MatchString(k) }
	if len(c.Kinds) > 32 || slices.ContainsFunc(c.Kinds, func(k string) bool { return !word(k) }) {
		return ViewError("config.kinds", "not_a_kind")
	}
	if len(c.Labels) > 32 {
		return ViewError("config.labels", "too_many")
	}
	for k, t := range c.Labels {
		if !word(k) {
			return ViewError("config.labels", "not_a_kind")
		}
		if err := checkTexts("config.labels."+k, t); err != nil {
			return err
		}
	}
	if c.GroupBy != nil && *c.GroupBy != "kind" && *c.GroupBy != "month" {
		return ViewError("config.group_by", "not_a_grouping")
	}
	return nil
}
