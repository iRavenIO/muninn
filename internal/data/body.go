package data

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// A body of a few megabytes can say millions of values. So it is read as bytes first, then for the file it names, and
// for its statements only when the caller has access and the memory is there; and what it says is counted on the way.

// bodyNeed is the most memory that a body of size bytes is decoded to: the texts and blobs in it, which are not longer
// than they are written, and the values. Its own bytes are counted when they are read.
func bodyNeed(size, statements int) int64 {
	const value = 64 // a value in a list that grew
	return int64(size) + int64(statements*sqlbox.MaxParams*value)
}

// taken is what a change with an Idempotency-Key has done before its key was looked up: the access, the right to
// write, one more statement of the caller, and the body, counted and read.
type taken struct {
	a     who.Access
	wr    *who.Writer
	p     *place
	body  []byte
	spent time.Duration // on the access, the body apart
}

type takenKey struct{}

// takenBefore is what was taken for this request, or nil when the handler has to take it itself.
func takenBefore(r *http.Request) *taken {
	t, _ := r.Context().Value(takenKey{}).(*taken)
	return t
}

// counted is the httpx.Counter of the routes that change something and take an Idempotency-Key. Their body is read
// before the key is looked up, so it is counted here, by the same rules and in the same order as without a key, and
// once: the handler takes what is here. fitted holds the body to what bodies may take together.
func (h *Handlers) counted(fitted bool) httpx.Counter {
	return func(w http.ResponseWriter, r *http.Request, most int64) ([]byte, *http.Request, func(), error) {
		t, began := &taken{}, time.Now()
		var err error
		if t.a, t.p, err = h.enter(r); err != nil {
			return nil, nil, nil, err
		}
		t.wr, err = t.a.Write()
		t.spent = time.Since(began)
		if err == nil {
			t.body, err = h.read(w, r, t.p, most, fitted)
		}
		if err != nil {
			t.p.end()
			return nil, nil, nil, err
		}
		// The bytes live until the answer is kept, which is after the handler: so does their count.
		t.p.held = true
		end := func() { t.p.held = false; t.p.end() }
		return t.body, r.WithContext(context.WithValue(r.Context(), takenKey{}, t)), end, nil
	}
}

// read reads the body, of at most most bytes, and when it is fitted of at most what bodies may take together. It counts for p, until p ends, before a byte of it is read: as long as
// the request says it is, or as long as it may be.
func (h *Handlers) read(w http.ResponseWriter, r *http.Request, p *place, most int64, fitted bool) ([]byte, error) {
	route := most
	if fitted {
		most = min(most, h.bodyMemory())
	}
	// A body that the route takes and the container cannot hold is refused as all that never fits.
	tooLong := func(size int64) error {
		if size <= route && size > h.bodyBound() {
			return errNeverFits()
		}
		return errs.New("invalid_request", map[string]any{"max_bytes": most})
	}
	size := r.ContentLength
	if size > most {
		return nil, tooLong(size)
	}
	// A request that says it has no body takes no memory for one, and so does not queue for it.
	if size == 0 {
		return []byte{}, nil
	}
	if size < 0 {
		size = most
	}
	of, err := h.bodies.enter(p.caller)
	if err != nil {
		return nil, err
	}
	p.body = of
	if err := of.take(r.Context(), size, h.bodyMemory, h.bodyBound); err != nil {
		return nil, err
	}
	// Else a body that never comes would keep its place for ever.
	control := http.NewResponseController(w)
	_ = control.SetReadDeadline(time.Now().Add(cmp.Or(h.slow, stall))) // the connection's own clock
	// Large enough from the start: a buffer that grows holds its bytes twice.
	b := bytes.NewBuffer(make([]byte, 0, size+1+bytes.MinRead))
	if _, err := b.ReadFrom(io.LimitReader(r.Body, size+1)); err != nil {
		return nil, errs.New("invalid_request")
	}
	if int64(b.Len()) > size {
		return nil, tooLong(int64(b.Len()))
	}
	_ = control.SetReadDeadline(time.Time{})
	return b.Bytes(), nil
}

// field reads the value of one field.
type field func(d *jsontext.Decoder) error

// decode reads the one object that b has to be. A field that is not in the list, or is there twice, is refused.
func decode(b []byte, list map[string]field) error {
	// The names of an object are not kept, which would take many times their length: this code looks for a second one.
	d := jsontext.NewDecoder(bytes.NewReader(b), jsontext.AllowDuplicateNames(true))
	err := object(d, list)
	if err == nil {
		if _, end := d.ReadToken(); !errors.Is(end, io.EOF) {
			err = errors.New("data: more than one value")
		}
	}
	var known *errs.Error
	if err != nil && !errors.As(err, &known) {
		return errs.New("invalid_request") // what jsontext says can quote the body
	}
	return err
}

func object(d *jsontext.Decoder, list map[string]field) error {
	if d.PeekKind() != '{' {
		return errs.New("invalid_request")
	}
	if _, err := d.ReadToken(); err != nil {
		return err
	}
	seen := make(map[string]bool, len(list))
	for d.PeekKind() != '}' {
		t, err := d.ReadToken()
		if err != nil {
			return err
		}
		name := t.String()
		f := list[name]
		if f == nil || seen[name] {
			return httpx.Invalid(name)
		}
		seen[name] = true
		if d.PeekKind() == 'n' {
			f = skip
		}
		if err := f(d); errors.Is(err, errKind) {
			return httpx.Invalid(name)
		} else if err != nil {
			return err
		}
	}
	_, err := d.ReadToken()
	return err
}

// array reads a list of at most most items.
func array(d *jsontext.Decoder, most int, item field) error {
	if d.PeekKind() != '[' {
		return errKind
	}
	if _, err := d.ReadToken(); err != nil {
		return err
	}
	for n := 0; d.PeekKind() != ']'; n++ {
		if n == most {
			return errKind
		}
		if err := item(d); err != nil {
			return err
		}
	}
	_, err := d.ReadToken()
	return err
}

// errKind is a value that its field cannot have.
var errKind = errors.New("data: a value of another kind")

func skip(d *jsontext.Decoder) error { return d.SkipValue() }

func text(to *string) field {
	return func(d *jsontext.Decoder) error {
		if d.PeekKind() != '"' {
			return errKind
		}
		t, err := d.ReadToken()
		if err == nil {
			*to = t.String()
		}
		return err
	}
}

func number(to *int) field {
	return func(d *jsontext.Decoder) error {
		if d.PeekKind() != '0' {
			return errKind
		}
		b, err := d.ReadValue()
		if err != nil {
			return err
		}
		if *to, err = strconv.Atoi(string(b)); err != nil {
			return errKind
		}
		return nil
	}
}

// params are the values of a statement: null, numbers, texts, and {"$blob": "<base64>"}.
func params(to *[]any) field {
	return func(d *jsontext.Decoder) error {
		return array(d, sqlbox.MaxParams, func(d *jsontext.Decoder) error {
			v, err := param(d)
			*to = append(*to, v)
			return err
		})
	}
}

func param(d *jsontext.Decoder) (any, error) {
	switch d.PeekKind() {
	case 'n':
		return nil, d.SkipValue()
	case '"':
		var s string
		err := text(&s)(d)
		return s, err
	case '0':
		b, err := d.ReadValue()
		if err != nil {
			return nil, err
		}
		if n, err := strconv.ParseInt(string(b), 10, 64); err == nil {
			return n, nil
		}
		f, err := strconv.ParseFloat(string(b), 64)
		if err != nil {
			return nil, errKind
		}
		return f, nil
	case '{':
		return blobParam(d)
	case 0: // the body ends here, or is no JSON
		return nil, d.SkipValue()
	}
	return nil, errKind
}

func blobParam(d *jsontext.Decoder) (any, error) {
	if _, err := d.ReadToken(); err != nil {
		return nil, err
	}
	var name, s string
	if err := text(&name)(d); err != nil {
		return nil, err
	}
	if name != "$blob" {
		return nil, errKind
	}
	if err := text(&s)(d); err != nil {
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || d.PeekKind() != '}' {
		return nil, errKind
	}
	_, err = d.ReadToken()
	return b, err
}

func statements(to *[]sqlbox.Stmt) field {
	return func(d *jsontext.Decoder) error {
		return array(d, sqlbox.MaxStatements, func(d *jsontext.Decoder) error {
			if d.PeekKind() != '{' {
				return errKind
			}
			var s sqlbox.Stmt
			err := object(d, map[string]field{"sql": text(&s.SQL), "params": params(&s.Params)})
			*to = append(*to, s)
			return err
		})
	}
}
