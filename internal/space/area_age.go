package space

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
)

// rulesName is the object that holds the rules of age. It lies beside the objects, where no key of a caller leads.
const rulesName = "s3r/rules"

// MostRules is how many rules of age an area has at most.
const MostRules = 20

// Rule ends the objects whose keys begin with Prefix when they are Days old.
type Rule struct {
	ID     string `json:"id"`
	Prefix string `json:"prefix"`
	Days   int    `json:"days"`
	// Off keeps the rule and does nothing with it.
	Off bool `json:"off,omitempty"`
}

type ruleList struct {
	V     int    `json:"v"`
	Rules []Rule `json:"rules"`
}

// Rules gives the rules of age. None were set is not_found.
func (a *Area) Rules(ctx context.Context) ([]Rule, error) {
	k, err := a.sp.key(ctx)
	if err != nil {
		return nil, err
	}
	defer clear(k)
	return a.rules(ctx, k)
}

func (a *Area) rules(ctx context.Context, k []byte) ([]Rule, error) {
	b, err := a.small(ctx, k, rulesName)
	if err != nil {
		return nil, err
	}
	var l ruleList
	if json.Unmarshal(b, &l) != nil || l.V != HeadForm {
		return nil, errs.New("internal_error")
	}
	return l.Rules, nil
}

// SetRules writes the rules of age in place of those before.
func (w *AreaWriter) SetRules(ctx context.Context, rules []Rule) error {
	k, err := w.sp.key(ctx)
	if err != nil {
		return err
	}
	defer clear(k)
	b, err := json.Marshal(ruleList{HeadForm, rules})
	if err != nil {
		return err
	}
	return w.putSmall(ctx, k, rulesName, b)
}

// RemoveRules removes the rules of age. None is success.
func (w *AreaWriter) RemoveRules(ctx context.Context) error {
	at, _ := w.place(rulesName)
	// Proof: the caller may write the area, and asks for it.
	return w.store().Delete(ctx, at)
}

// AreaEnded is how much of an area ended by its age.
type AreaEnded struct{ Objects, Uploads int }

// EndByAge removes the objects that a rule of age ends, the uploads that were begun longer ago than uploads and are still open, and
// the parts that no object names. now is the time of the store, by which the ages are counted.
func (sp *Space) EndByAge(ctx context.Context, now time.Time, uploads time.Duration) (AreaEnded, error) {
	w := sp.AreaWriter()
	var n AreaEnded
	k, names, err := w.named(ctx)
	if err != nil {
		return n, err
	}
	defer clear(k)
	var failed error
	n.Uploads, err = w.endUploads(ctx, k, now, uploads)
	failed = errors.Join(failed, err)
	failed = errors.Join(failed, w.endParts(ctx, k, names, now))
	rules, err := w.rules(ctx, k)
	if err != nil && !errs.Is(err, "not_found") {
		return n, errors.Join(failed, err)
	}
	rules = slices.DeleteFunc(rules, func(r Rule) bool { return r.Off })
	if len(rules) > 0 {
		n.Objects, err = w.endObjects(ctx, k, names, rules, now)
		failed = errors.Join(failed, err)
	}
	return n, failed
}

func (w *AreaWriter) endUploads(ctx context.Context, k []byte, now time.Time, age time.Duration) (ended int, err error) {
	at, _ := w.place(openDir)
	var old []string
	for o, err := range w.store().Folder(ctx, at) {
		if err != nil {
			return 0, err
		}
		if id := strings.TrimPrefix(o.Key, at); ids.Valid(id, uploadPrefix) && now.Sub(o.Modified) > age {
			old = append(old, id)
		}
	}
	for _, id := range old {
		h, err := w.opened(ctx, k, "", id)
		if err == nil {
			err = w.Abort(ctx, string(h.Key), id)
		}
		switch {
		case err == nil:
			ended++
		case errors.Is(err, ErrNoUpload), errs.Is(err, "rate_limited"):
			// Its caller ends or completes it now.
		default:
			return ended, err
		}
	}
	return ended, nil
}

// endParts removes the folders of parts that belong to no open upload and to no object: what was left when a removal failed.
func (w *AreaWriter) endParts(ctx context.Context, k []byte, n names, now time.Time) error {
	at, _ := w.place(partsDir)
	var all []string
	for o, err := range w.store().Folder(ctx, at) {
		if err != nil {
			return err
		}
		if id := strings.TrimSuffix(strings.TrimPrefix(o.Key, at), "/"); ids.Valid(id, uploadPrefix) {
			all = append(all, id)
		}
	}
	return atOnce(len(all), func(i int) error {
		id := all[i]
		for o, err := range w.store().Folder(ctx, at+id+"/") {
			if err != nil {
				return err
			}
			if now.Sub(o.Modified) <= orphanAge {
				return nil
			}
		}
		// This is asked first. Only an upload that is open can still get an object, so after a no the next answer does not change.
		if _, err := w.opened(ctx, k, "", id); !errors.Is(err, ErrNoUpload) {
			return err
		}
		used, err := w.used(ctx, k, n, id)
		if err != nil || used {
			return err
		}
		return w.drop(ctx, id)
	})
}

// used tells whether an object names an upload.
func (w *AreaWriter) used(ctx context.Context, k []byte, n names, id string) (bool, error) {
	l, err := w.list(ctx, k, id)
	if errs.Is(err, "not_found") {
		return false, nil // the list is written before the object
	}
	if err != nil {
		return false, err
	}
	name, err := n.object(string(l.Key))
	if err != nil {
		return false, err
	}
	o, err := w.open(ctx, k, name)
	if errs.Is(err, "not_found") {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return o.Head.Parts != nil && o.Head.Parts.Upload == id, o.rest.Close()
}

// endObjects goes over all objects once, in the order of the store, and looks closer only at those that are old enough.
func (w *AreaWriter) endObjects(ctx context.Context, k []byte, n names, rules []Rule, now time.Time) (ended int, err error) {
	ends := func(key string, o blob.Object) bool {
		return slices.ContainsFunc(rules, func(r Rule) bool {
			return strings.HasPrefix(key, r.Prefix) && now.Sub(o.Modified) >= time.Duration(r.Days)*24*time.Hour
		})
	}
	at, _ := w.at("")
	for after := ""; ; {
		page, err := w.store().List(ctx, at, after)
		if err != nil {
			return ended, err
		}
		for _, o := range page {
			after = o.Key
			name := strings.TrimPrefix(o.Key, at)
			if !strings.HasSuffix(name, objectMarker) || !slices.ContainsFunc(rules, func(r Rule) bool { return ends(r.Prefix, o) }) {
				continue
			}
			key, known := n.key(name)
			if !known {
				one, err := w.open(ctx, k, name)
				if errs.Is(err, "not_found") {
					continue
				}
				if err != nil {
					return ended, err
				}
				key = one.Key
				_ = one.rest.Close()
			}
			if !ends(key, o) {
				continue
			}
			// It may have been written over since it was listed.
			if is, err := w.store().Stat(ctx, o.Key); errs.Is(err, "not_found") || err == nil && is.ETag != o.ETag {
				continue
			} else if err != nil {
				return ended, err
			}
			if err := w.Delete(ctx, key); err != nil {
				return ended, err
			}
			ended++
		}
		if len(page) < listPage {
			return ended, nil
		}
	}
}
