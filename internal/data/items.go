package data

import (
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/errs"
)

// The bounds of what one request says about items.
const (
	maxItems  = 500 // that it writes, or deletes by their ids
	maxNear   = 100 // that it asks for
	maxTags   = 16
	maxTagKey = 128 // bytes
)

// An error about items says where it is, by the number of the item and the name of the field, and never what is there.

// ofItem says which item an error is about.
func ofItem(err error, i int) error {
	var known *errs.Error
	switch {
	case errors.Is(err, errKind):
		return errs.New("invalid_request", map[string]any{"field": "items", "item": i})
	case errors.As(err, &known) && (known.Code == "invalid_request" || known.Code == "dimension_mismatch"):
		details := map[string]any{"item": i}
		for k, v := range known.Details {
			details[k] = v
		}
		return errs.New(known.Code, details)
	}
	return err
}

// itemID reads the id of an item: any text of 1 to 128 characters without control characters. Two ids are one when
// their bytes are the same.
func itemID(to *string) field {
	return func(d *jsontext.Decoder) error {
		if err := text(to)(d); err != nil {
			return err
		}
		if n := utf8.RuneCountInString(*to); n < 1 || n > vec.MaxID || strings.ContainsFunc(*to, unicode.IsControl) {
			return errKind
		}
		return nil
	}
}

// vector reads a list of exactly dimension numbers that a 32-bit float can hold, as they are stored. It reads no
// further than one number too many.
func vector(to *[]byte, dimension int) field {
	return func(d *jsontext.Decoder) error {
		if d.PeekKind() != '[' {
			return errKind
		}
		if _, err := d.ReadToken(); err != nil {
			return err
		}
		wrong := errs.New("dimension_mismatch", map[string]any{"dimension": dimension})
		out := make([]byte, 0, 4*dimension)
		for d.PeekKind() != ']' {
			if len(out) == 4*dimension {
				return wrong
			}
			if d.PeekKind() != '0' {
				if d.PeekKind() == 0 {
					return d.SkipValue() // the body ends here, or is no JSON
				}
				return errKind
			}
			b, err := d.ReadValue()
			if err != nil {
				return err
			}
			f, err := strconv.ParseFloat(string(b), 32)
			if err != nil || math.IsInf(f, 0) {
				return errKind
			}
			out = binary.LittleEndian.AppendUint32(out, math.Float32bits(float32(f)))
		}
		if len(out) != 4*dimension {
			return wrong
		}
		*to = out
		_, err := d.ReadToken()
		return err
	}
}

// tags reads one flat object of texts, numbers and booleans, in the order of its keys.
func tags(to *vec.Filter) field {
	return func(d *jsontext.Decoder) error {
		if d.PeekKind() != '{' {
			return errKind
		}
		if _, err := d.ReadToken(); err != nil {
			return err
		}
		out := vec.Filter{}
		for d.PeekKind() != '}' {
			if len(out) == maxTags {
				return errKind
			}
			t, err := d.ReadToken()
			if err != nil {
				return err
			}
			key := t.String()
			// These are what a path of SQLite can hold between quotes.
			if len(key) < 1 || len(key) > maxTagKey || strings.ContainsAny(key, `"\`) || strings.ContainsFunc(key, unicode.IsControl) ||
				slices.ContainsFunc(out, func(t vec.Tag) bool { return t.Key == key }) {
				return errKind
			}
			v, err := tag(d)
			if err != nil {
				return err
			}
			out = append(out, vec.Tag{Key: key, Value: v})
		}
		slices.SortFunc(out, func(a, b vec.Tag) int { return strings.Compare(a.Key, b.Key) })
		*to = out
		_, err := d.ReadToken()
		return err
	}
}

// tag reads the value of a tag. A number stays as it is written.
func tag(d *jsontext.Decoder) ([]byte, error) {
	switch d.PeekKind() {
	case '"':
		s := ""
		if err := text(&s)(d); err != nil {
			return nil, err
		}
		if strings.ContainsRune(s, 0) {
			return nil, errKind // SQLite would compare it up to there
		}
		return jsontext.AppendQuote(nil, s)
	case '0':
		b, err := d.ReadValue()
		if err != nil {
			return nil, err
		}
		if _, err := strconv.ParseFloat(string(b), 64); err != nil {
			return nil, errKind
		}
		return slices.Clone(b), nil
	case 't', 'f':
		b, err := d.ReadValue()
		return slices.Clone(b), err
	case 0:
		return nil, d.SkipValue()
	}
	return nil, errKind
}

// writtenTags is a list of tags as it is stored.
func writtenTags(f vec.Filter) (string, error) {
	b := []byte{'{'}
	for i, t := range f {
		if i > 0 {
			b = append(b, ',')
		}
		var err error
		if b, err = jsontext.AppendQuote(b, t.Key); err != nil {
			return "", err
		}
		b = append(append(b, ':'), t.Value...)
	}
	return string(append(b, '}')), nil
}

// itemList reads the list of items of an upload. With embed the vectors are Muninn's to make, and each item has a text.
func itemList(to *[]vec.Item, dimension int, embed bool) field {
	return func(d *jsontext.Decoder) error {
		seen := map[string]bool{}
		return array(d, maxItems, func(d *jsontext.Decoder) error {
			it, err := item(d, dimension, embed)
			if err == nil && seen[it.ID] {
				err = errs.New("invalid_request", map[string]any{"field": "id", "reason": "twice"})
			}
			if err != nil {
				return ofItem(err, len(*to))
			}
			seen[it.ID] = true
			*to = append(*to, it)
			return nil
		})
	}
}

func item(d *jsontext.Decoder, dimension int, embed bool) (vec.Item, error) {
	var it vec.Item
	if d.PeekKind() != '{' {
		return it, errKind
	}
	var said *string
	var all vec.Filter
	err := object(d, map[string]field{"id": itemID(&it.ID), "vector": vector(&it.Vector, dimension), "tags": tags(&all),
		"text": func(d *jsontext.Decoder) error {
			s := ""
			if err := text(&s)(d); err != nil {
				return err
			}
			if len(s) > vec.MaxText {
				return errKind
			}
			said = &s
			return nil
		}})
	if err != nil {
		return it, err
	}
	missing := func(field string) error { return errs.New("invalid_request", map[string]any{"field": field}) }
	if it.ID == "" {
		return it, missing("id")
	}
	switch {
	case embed && it.Vector != nil, !embed && it.Vector == nil:
		return it, missing("vector")
	case embed && (said == nil || strings.TrimSpace(*said) == ""):
		return it, missing("text")
	}
	it.Text = said
	if it.Tags, err = writtenTags(all); err != nil {
		return it, err
	}
	if len(it.Tags) > vec.MaxTags {
		return it, missing("tags")
	}
	return it, nil
}
