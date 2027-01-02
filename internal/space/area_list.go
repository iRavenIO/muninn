package space

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/errs"
)

const (
	// headsAtOnce is how many first lines one list reads at a time.
	headsAtOnce = 16
	// learnUp is how many names that cannot be opened are gathered before their objects are read.
	learnUp = 256
	// behind stands after every key of a folder: no key holds this byte.
	behind = "\xff"
)

// AreaPage is one page of a list: the objects and, with a delimiter, the folders, whose keys end with a slash.
type AreaPage struct {
	Objects []AreaObject
	Folders []string
	// More tells whether others come after Last.
	More bool
	Last string
}

// entry is an object of a folder, or a folder in it, whose key ends with a slash.
type entry struct {
	AreaObject
	// name is the stored name within the area, and size that of the sealed object or -1.
	name   string
	folder bool
}

// done tells whether nothing of an entry comes after a key.
func (e entry) done(after string) bool {
	if e.folder {
		return e.Key+behind <= after
	}
	return e.Key <= after
}

// walk is one list.
type walk struct {
	a      *Area
	n      names
	key    []byte
	prefix string
	after  string
	flat   bool // folders are entries of the page
}

// List gives most objects whose keys begin with prefix and come after after, in the order of the keys. With folders it gives what
// lies deeper as the folder that it is in. After a folder, Last stands behind everything in it.
func (a *Area) List(ctx context.Context, prefix string, folders bool, after string, most int) (AreaPage, error) {
	key, n, err := a.named(ctx)
	if err != nil {
		return AreaPage{}, err
	}
	defer clear(key)
	w := &walk{a: a, n: n, key: key, prefix: prefix, after: after, flat: folders}
	above := prefix[:strings.LastIndexByte(prefix, '/')+1]
	if most < 1 || above != "" && !AreaKey(strings.TrimSuffix(above, "/")) {
		return AreaPage{}, nil
	}
	in, err := n.folder(above)
	if err != nil {
		return AreaPage{}, err
	}
	if len(in) >= longestName {
		return AreaPage{}, nil
	}
	found, err := w.list(ctx, above, in, most+1)
	if err != nil {
		return AreaPage{}, err
	}
	p := AreaPage{More: len(found) > most}
	for _, e := range found[:min(most, len(found))] {
		if p.Last = e.Key; e.folder {
			p.Folders = append(p.Folders, e.Key)
			p.Last += behind
		} else {
			p.Objects = append(p.Objects, e.AreaObject)
		}
	}
	return p, nil
}

// list goes through the folders in the order of the keys.
func (w *walk) list(ctx context.Context, above, in string, most int) ([]entry, error) {
	var out []entry
	for {
		level, next, err := w.level(ctx, above, in, most)
		if err != nil {
			return nil, err
		}
		for _, e := range level {
			if !e.folder || w.flat {
				out = append(out, e)
			} else {
				deeper, err := w.list(ctx, e.Key, e.name, most-len(out))
				if err != nil {
					return nil, err
				}
				out = append(out, deeper...)
			}
			if len(out) >= most {
				return out[:most], nil
			}
		}
		if next == "" {
			return out, nil
		}
		// Some of these had nothing to give, so there may be more entries behind them.
		w.after = next
	}
}

// level gives the least most entries of one folder, and behind what the next ones are, or nothing if there are none. The store knows another order, so it reads the whole folder each time.
func (w *walk) level(ctx context.Context, above, in string, most int) (out []entry, next string, err error) {
	var unread []entry
	add := func(e entry) {
		if !strings.HasPrefix(e.Key, w.prefix) || e.done(w.after) {
			return
		}
		out = append(out, e)
		// Twice as many are held before the greater half goes, so that the memory does not grow with the folder.
		if len(out) >= 2*most+learnUp {
			slices.SortFunc(out, byKey)
			out = slices.Delete(out, most, len(out))
		}
	}
	at, _ := w.a.at("")
	for o, err := range w.a.store().Folder(ctx, at+in) {
		if err != nil {
			return nil, "", err
		}
		name := strings.TrimPrefix(o.Key, at)
		e := entry{name: name, folder: strings.HasSuffix(name, "/")}
		last := strings.TrimPrefix(name, in)
		if e.folder {
			last = strings.TrimSuffix(last, "/")
		} else {
			if last, _ = strings.CutSuffix(last, objectMarker); in+last+objectMarker != name {
				continue // nothing that the door wrote
			}
			if e.AreaObject, err = told(o); err != nil {
				continue
			}
		}
		if strings.HasPrefix(last, hashedMarker) {
			if unread = append(unread, e); len(unread) == learnUp {
				if err := w.learn(ctx, above, unread, add); err != nil {
					return nil, "", err
				}
				unread = unread[:0]
			}
			continue
		}
		part, ok := w.n.part(above, last)
		if !ok {
			continue
		}
		if e.Key = above + part; e.folder {
			e.Key += "/"
		}
		add(e)
	}
	if err := w.learn(ctx, above, unread, add); err != nil {
		return nil, "", err
	}
	slices.SortFunc(out, byKey)
	if len(out) >= most {
		out = out[:most]
		if next = out[most-1].Key; out[most-1].folder {
			next += behind
		}
	}
	// The store does not know the size of what came in parts. It is read for these alone, and not for the whole folder.
	gone := make([]bool, len(out))
	err = atOnce(len(out), func(i int) error {
		if out[i].folder || out[i].Size != inParts {
			return nil
		}
		o, err := w.a.open(ctx, w.key, out[i].name)
		if errs.Is(err, "not_found") {
			gone[i] = true
			return nil
		}
		if err != nil {
			return err
		}
		out[i].AreaObject = o.AreaObject
		return o.rest.Close()
	})
	left := out[:0]
	for i, e := range out {
		if !gone[i] {
			left = append(left, e)
		}
	}
	return left, next, err
}

func byKey(x, y entry) int { return cmp.Compare(x.Key, y.Key) }

// learn reads the keys of entries whose names say nothing.
func (w *walk) learn(ctx context.Context, above string, es []entry, add func(entry)) error {
	gone := make([]bool, len(es))
	if err := atOnce(len(es), func(i int) error {
		err := w.read(ctx, above, &es[i])
		if errs.Is(err, "not_found") {
			gone[i], err = true, nil // it was deleted meanwhile
		}
		return err
	}); err != nil {
		return err
	}
	for i, e := range es {
		if !gone[i] {
			add(e)
		}
	}
	return nil
}

func (w *walk) read(ctx context.Context, above string, e *entry) error {
	name := e.name
	if e.folder {
		// Any object in the folder names it.
		at, _ := w.a.at("")
		page, err := w.a.store().List(ctx, at+name, "")
		if err != nil {
			return err
		}
		i := slices.IndexFunc(page, func(o blob.Object) bool { return strings.HasSuffix(o.Key, objectMarker) })
		if i < 0 {
			return errs.New("not_found")
		}
		name = strings.TrimPrefix(page[i].Key, at)
	}
	o, err := w.a.open(ctx, w.key, name)
	if err != nil {
		return err
	}
	defer func() { _ = o.rest.Close() }()
	if !e.folder {
		e.Size = o.Size
	}
	e.Head = o.Head
	if e.Key = o.Key; e.folder {
		part, _, _ := strings.Cut(strings.TrimPrefix(o.Key, above), "/")
		e.Key = above + part + "/"
	}
	return nil
}
