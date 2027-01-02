// Package s3 is the service `s3`: the object calls of S3 on the area of a space, for the tools that speak nothing else.
package s3

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/logx"

	"github.com/iRavenIO/muninn/internal/s3/sign"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/who"
)

// Root is where every address of the door begins. What follows is the space, and then the key.
const Root = "/muninn/s3/"

// perMinute is how many calls one caller may make. A folder that is copied is one call for each file, so it is more than elsewhere.
const perMinute = 6000

// Handlers answers the routes of the service.
type Handlers struct {
	Gate  *who.Gate
	Clock clock.Clock
	// Stall is how long a caller may send or take nothing before the connection is broken off; 0 means stallAfter.
	Stall time.Duration
}

// Routes registers the routes of the service. They work only behind Front.
func (h *Handlers) Routes(r *authz.Router) {
	read := authz.Rule{Permission: "muninn.shared.read", AllowUser: true, UserScope: "muninn.user", Run: true}
	write := authz.Rule{Permission: "muninn.shared.write", AllowUser: true, UserScope: "muninn.user", Run: true}
	often := httpx.Rate("s3", perMinute)
	r.Handle("GET "+Root+"{space}", h.signed(h.bucket), read, often)
	r.Handle("GET "+Root+"{space}/{key...}", h.signed(h.get), read, often)
	r.Handle("PUT "+Root+"{space}/{key...}", h.signed(h.put), write, often, httpx.Body(mostSent))
	// Without a key these are about a whole space. Without a route the router would send them to another address.
	for _, method := range []string{"PUT ", "POST ", "DELETE "} {
		r.Handle(method+Root+"{space}", h.signed(h.whole), write, often)
	}
	r.Handle("POST "+Root+"{space}/{key...}", h.signed(h.post), write, often, httpx.Body(mostNamed))
	r.Handle("DELETE "+Root+"{space}/{key...}", h.signed(h.remove), write, often)
}

// whole answers what changes something about a whole space: the rules of age, and nothing else.
func (h *Handlers) whole(w http.ResponseWriter, r *http.Request, s *sign.Signed) error {
	if r.URL.Query().Has("lifecycle") {
		switch r.Method {
		case http.MethodPut:
			return h.setAge(w, r, s)
		case http.MethodDelete:
			return h.removeAge(w, r)
		}
	}
	return notSupported("This call on a whole space is not supported.")
}

type signedKey struct{}

// Front stands before the router. It takes the credential out of the signature, so that the caller is found as on every other route,
// and gives every error the form that a client of S3 reads. The signature itself is checked behind it, by signed.
func (h *Handlers) Front(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ours := strings.CutPrefix(r.URL.Path, Root)
		if !ours {
			next.ServeHTTP(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPost, http.MethodDelete:
		default:
			write(w, r, notSupported("This call is not supported."))
			return
		}
		// Before the router: it would send a key with an empty or a dotted part to another address.
		if _, key, _ := strings.Cut(rest, "/"); key != "" && !space.AreaKey(key) {
			write(w, r, badKey())
			return
		}
		s, err := sign.Read(r, h.Clock.Now())
		if err != nil {
			write(w, r, err)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), signedKey{}, s))
		r.Header.Set("Authorization", "Bearer "+s.Token)
		t := &translated{ResponseWriter: w}
		next.ServeHTTP(t, r)
		t.finish(r)
	})
}

// signed checks the signature, and answers an error of the handler.
func (h *Handlers) signed(next func(http.ResponseWriter, *http.Request, *sign.Signed) error) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		s, _ := r.Context().Value(signedKey{}).(*sign.Signed)
		if s == nil {
			return errs.New("internal_error")
		}
		err := s.Check(r)
		if err == nil {
			err = next(w, r, s)
		}
		var known *errs.Error
		if err == nil || errors.As(err, &known) {
			return err // finish gives it its form
		}
		if _, ok := told(err); !ok {
			return err // it is logged and becomes internal_error
		}
		write(w, r, err)
		return nil
	}
}

// fault is an error as S3 has it.
type fault struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string
	Message   string
	RequestID string `xml:"RequestId,omitempty"`
	status    int
}

func (f *fault) Error() string { return f.Code + ": " + f.Message }

func refuse(status int, code, message string) error {
	return &fault{status: status, Code: code, Message: message}
}

func notSupported(message string) error {
	return refuse(http.StatusNotImplemented, "NotImplemented", message)
}

func badKey() error {
	return refuse(http.StatusBadRequest, "InvalidArgument",
		"A key is UTF-8 text of at most 1,024 bytes, and no part between two slashes is empty, a dot or two dots.")
}

// told gives an error of this package, of the signature or of the area its form.
func told(err error) (*fault, bool) {
	var f *fault
	if errors.As(err, &f) {
		return f, true
	}
	var s *sign.Error
	if errors.As(err, &s) {
		status := http.StatusBadRequest
		switch s.Code {
		case "AccessDenied", "InvalidAccessKeyId", "RequestTimeTooSkewed", "SignatureDoesNotMatch":
			status = http.StatusForbidden
		case "MissingContentLength":
			status = http.StatusLengthRequired
		case "NotImplemented":
			status = http.StatusNotImplemented
		}
		return &fault{status: status, Code: s.Code, Message: s.Message}, true
	}
	switch {
	case errors.Is(err, space.ErrAreaKey):
		err = badKey()
	case errors.Is(err, space.ErrAreaLong):
		err = refuse(http.StatusBadRequest, "KeyTooLongError", "The key has too many parts to be stored.")
	case errors.Is(err, space.ErrHead):
		err = refuse(http.StatusBadRequest, "MetadataTooLarge", "The metadata of the object is too large.")
	case errors.Is(err, space.ErrNoUpload):
		err = refuse(http.StatusNotFound, "NoSuchUpload", "There is no open upload with this id for this key.")
	case errors.Is(err, space.ErrPart):
		err = refuse(http.StatusBadRequest, "InvalidPart", "A part is not there, has another ETag, or has a number that is not from 1 to 10,000.")
	case errors.Is(err, space.ErrPartOrder):
		err = refuse(http.StatusBadRequest, "InvalidPartOrder", "The parts must be in the order of their numbers.")
	case errors.Is(err, space.ErrPartSmall):
		err = refuse(http.StatusBadRequest, "EntityTooSmall", "Every part but the last has at least 5 MiB.")
	case errors.Is(err, space.ErrPartSum):
		err = refuse(http.StatusBadRequest, "InvalidRequest", "The parts have another size together than x-amz-mp-object-size says.")
	case errors.Is(err, space.ErrCondition):
		err = notSupported("The object store of the installation has no conditional writes.")
	}
	ok := errors.As(err, &f)
	return f, ok
}

// known gives the code of S3 for one of ours. A client decides by it whether it tries again.
func known(code string, status int) (string, int) {
	switch code {
	case "missing_credentials", "forbidden", "consent_needed", "content_closed":
		return "AccessDenied", http.StatusForbidden
	case "invalid_token", "invalid_key", "wrong_kind_of_key":
		return "InvalidToken", http.StatusForbidden
	case "space_not_found":
		return "NoSuchBucket", http.StatusNotFound
	case "not_found":
		return "NoSuchKey", http.StatusNotFound
	case "rate_limited":
		return "SlowDown", http.StatusServiceUnavailable
	case "space_full":
		return code, http.StatusInsufficientStorage // no code of S3 says it
	case "invalid_request":
		return "InvalidArgument", http.StatusBadRequest
	}
	switch {
	case status == http.StatusServiceUnavailable:
		return "ServiceUnavailable", status
	case status >= http.StatusInternalServerError:
		return "InternalError", status
	}
	return code, status
}

func write(w http.ResponseWriter, r *http.Request, err error) {
	f, ok := told(err)
	if !ok {
		f = &fault{status: http.StatusInternalServerError, Code: "InternalError", Message: "The service failed."}
	}
	f.RequestID = httpx.RequestID(r)
	answer(w, r, f.status, f)
}

// answer writes a document.
func answer(w http.ResponseWriter, r *http.Request, status int, doc any) {
	b, err := xml.Marshal(doc)
	if err != nil {
		logx.Event(r.Context(), "handler.failed", logx.ErrorKind("unexpected"))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Del("Content-Length")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(append([]byte(xml.Header), b...))
	}
}

// translated holds back an error that the router or the handler answers in the form of every other route.
type translated struct {
	http.ResponseWriter
	status int
	held   bytes.Buffer
}

// Unwrap lets http.ResponseController reach the connection.
func (t *translated) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func (t *translated) WriteHeader(status int) {
	if status >= http.StatusBadRequest && strings.HasPrefix(t.Header().Get("Content-Type"), "application/json") {
		t.status = status
		return
	}
	t.ResponseWriter.WriteHeader(status)
}

func (t *translated) Write(b []byte) (int, error) {
	if t.status != 0 {
		return t.held.Write(b)
	}
	return t.ResponseWriter.Write(b)
}

func (t *translated) finish(r *http.Request) {
	if t.status == 0 {
		return
	}
	var is struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	if json.Unmarshal(t.held.Bytes(), &is) != nil || is.Error.Code == "" {
		is.Error.Code, is.Error.Message = "internal_error", "The service failed."
	}
	code, status := known(is.Error.Code, t.status)
	answer(t.ResponseWriter, r, status, &fault{Code: code, Message: is.Error.Message, RequestID: is.Error.RequestID})
}
