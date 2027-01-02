package s3

import (
	"encoding/xml"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/iRavenIO/odin/pkg/errs"

	"github.com/iRavenIO/muninn/internal/s3/sign"
	"github.com/iRavenIO/muninn/internal/space"
)

// mostDays is a hundred years.
const mostDays = 36_500

// other is an element that the door does not know.
type other struct{ XMLName xml.Name }

type ageRules struct {
	XMLName xml.Name  `xml:"LifecycleConfiguration"`
	Rule    []ageRule `xml:"Rule"`
	Other   []other   `xml:",any"`
}

type ageRule struct {
	ID     string  `xml:"ID"`
	Prefix *string `xml:"Prefix"`
	Filter *struct {
		Prefix string  `xml:"Prefix"`
		Other  []other `xml:",any"`
	} `xml:"Filter"`
	Status     string `xml:"Status"`
	Expiration *struct {
		Days  int     `xml:"Days"`
		Other []other `xml:",any"`
	} `xml:"Expiration"`
	Other []other `xml:",any"`
}

// setAge takes the rules by which objects end.
func (h *Handlers) setAge(w http.ResponseWriter, r *http.Request, s *sign.Signed) error {
	if _, err := asks(r, "lifecycle"); err != nil {
		return err
	}
	b, err := h.read(r, s)
	if err != nil {
		return err
	}
	rules, err := readAge(b)
	if err != nil {
		return err
	}
	area, err := h.writer(r)
	if err != nil {
		return err
	}
	if err := area.SetRules(r.Context(), rules); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func readAge(b []byte) ([]space.Rule, error) {
	var in ageRules
	if err := xml.Unmarshal(b, &in); err != nil {
		return nil, refuse(http.StatusBadRequest, "MalformedXML", "The rules cannot be read.")
	}
	unknown := in.Other
	for _, r := range in.Rule {
		unknown = append(unknown, r.Other...)
		if r.Filter != nil {
			unknown = append(unknown, r.Filter.Other...)
		}
		if r.Expiration != nil {
			unknown = append(unknown, r.Expiration.Other...)
		}
	}
	if len(unknown) > 0 {
		return nil, notSupported("The element " + unknown[0].XMLName.Local + " is not supported. A rule has a prefix and an expiration in days.")
	}
	wrong := func(message string) ([]space.Rule, error) {
		return nil, refuse(http.StatusBadRequest, "InvalidArgument", message)
	}
	if n := len(in.Rule); n == 0 || n > space.MostRules {
		return wrong("There are from 1 to " + strconv.Itoa(space.MostRules) + " rules.")
	}
	var out []space.Rule
	seen := map[string]bool{}
	for i, r := range in.Rule {
		rule := space.Rule{ID: r.ID, Off: r.Status == "Disabled"}
		if rule.ID == "" {
			rule.ID = "rule-" + strconv.Itoa(i+1)
		}
		switch {
		case r.Filter != nil && r.Prefix != nil:
			return wrong("A rule has its prefix in one place.")
		case r.Filter != nil:
			rule.Prefix = r.Filter.Prefix
		case r.Prefix != nil:
			rule.Prefix = *r.Prefix
		default:
			return wrong("A rule needs a prefix. An empty one is every object.")
		}
		if r.Expiration == nil || r.Expiration.Days < 1 || r.Expiration.Days > mostDays {
			return wrong("A rule needs an expiration of at least 1 day.")
		}
		rule.Days = r.Expiration.Days
		if r.Status != "Enabled" && r.Status != "Disabled" {
			return wrong("The status of a rule is Enabled or Disabled.")
		}
		if seen[rule.ID] || len(rule.ID) > 255 || len(rule.Prefix) > space.MostKey || !utf8.ValidString(rule.Prefix) {
			return wrong("Two rules have the same ID, or an ID or a prefix is too long.")
		}
		seen[rule.ID] = true
		out = append(out, rule)
	}
	return out, nil
}

// age gives the rules back.
func (h *Handlers) age(w http.ResponseWriter, r *http.Request) error {
	if _, err := asks(r, "lifecycle"); err != nil {
		return err
	}
	area, err := h.reader(r)
	if err != nil {
		return err
	}
	rules, err := area.Rules(r.Context())
	if errs.Is(err, "not_found") {
		return refuse(http.StatusNotFound, "NoSuchLifecycleConfiguration", "No rules of age were set.")
	}
	if err != nil {
		return err
	}
	type rule struct {
		ID     string
		Filter struct{ Prefix string }
		Status string
		Days   int `xml:"Expiration>Days"`
	}
	var out struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LifecycleConfiguration"`
		Rule    []rule
	}
	for _, r := range rules {
		one := rule{ID: r.ID, Status: "Enabled", Days: r.Days}
		one.Filter.Prefix = r.Prefix
		if r.Off {
			one.Status = "Disabled"
		}
		out.Rule = append(out.Rule, one)
	}
	answer(w, r, http.StatusOK, out)
	return nil
}

func (h *Handlers) removeAge(w http.ResponseWriter, r *http.Request) error {
	if _, err := asks(r, "lifecycle"); err != nil {
		return err
	}
	area, err := h.writer(r)
	if err != nil {
		return err
	}
	if err := area.RemoveRules(r.Context()); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
