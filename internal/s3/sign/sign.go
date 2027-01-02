// Package sign checks the signatures and check sums of S3 requests: Signature Version 4 in the headers, and the forms in which a
// body can come. It knows no space and no caller.
package sign

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"time"
)

// What every request to the door is signed with.
const (
	AccessKey = "odin"
	Region    = "odin"

	algorithm  = "AWS4-HMAC-SHA256"
	timeForm   = "20060102T150405Z"
	secretFrom = "odin-muninn-s3-v1"

	// MostApart is how far the time of a request may be from the clock.
	MostApart = 15 * time.Minute
)

// Error is a refusal in the words of S3.
type Error struct{ Code, Message string }

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func refuse(code, message string) *Error { return &Error{code, message} }

// Secret is the secret that belongs to a session token. Whoever holds the token can make it, and nobody else.
func Secret(token string) string { return hex.EncodeToString(sum([]byte(secretFrom), token)) }

func sum(key []byte, text string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(text))
	return m.Sum(nil)
}

// Signed is what a request says of its signature, before the signature is checked.
type Signed struct {
	// Token is the credential that the caller sent as the session token, or as a bearer token.
	Token string
	// bearer tells that the token came by itself, so there is no signature to check.
	bearer bool

	at, day   string
	headers   []string
	signature string
	// key signs the chunks of a body. It is there once Check has passed.
	key []byte
}

// Read takes the signature out of a request. It checks the form and the time, and not the signature.
func Read(r *http.Request, now time.Time) (*Signed, error) {
	for name := range r.URL.Query() {
		if strings.HasPrefix(strings.ToLower(name), "x-amz-") {
			return nil, refuse("NotImplemented", "A signature in the address is not supported. Sign the headers.")
		}
	}
	given := r.Header.Values("Authorization")
	if len(given) == 0 {
		return nil, refuse("AccessDenied", "The request is not signed.")
	}
	name, rest, _ := strings.Cut(given[0], " ")
	if token := strings.TrimSpace(rest); len(given) == 1 && strings.EqualFold(name, "Bearer") && token != "" {
		return &Signed{Token: token, bearer: true}, nil
	}
	if len(given) > 1 || name != algorithm {
		return nil, refuse("InvalidRequest", "The signature must be of the kind "+algorithm+", or a bearer token must come in its place.")
	}
	s := &Signed{Token: r.Header.Get("X-Amz-Security-Token")}
	var credential string
	for part := range strings.SplitSeq(rest, ",") {
		field, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch field {
		case "Credential":
			credential = value
		case "SignedHeaders":
			s.headers = strings.Split(value, ";")
		case "Signature":
			s.signature = value
		}
	}
	scope := strings.Split(credential, "/")
	if len(scope) != 5 || scope[3] != "s3" || scope[4] != "aws4_request" || s.signature == "" || !slices.Contains(s.headers, "host") {
		return nil, refuse("AuthorizationHeaderMalformed", "The header Authorization is not complete.")
	}
	if scope[0] != AccessKey {
		return nil, refuse("InvalidAccessKeyId", "The access key id is always "+AccessKey+".")
	}
	if scope[2] != Region {
		return nil, refuse("AuthorizationHeaderMalformed", "The region is always "+Region+".")
	}
	if s.Token == "" {
		return nil, refuse("AccessDenied", "A credential of Odin must come as the session token.")
	}
	s.day = scope[1]
	s.at = r.Header.Get("X-Amz-Date")
	at, err := time.Parse(timeForm, s.at)
	if err != nil || at.Format("20060102") != s.day {
		return nil, refuse("AccessDenied", "The header X-Amz-Date is missing or wrong.")
	}
	if d := now.Sub(at); d > MostApart || d < -MostApart {
		return nil, refuse("RequestTimeTooSkewed", "The time of the request is more than 15 minutes from the clock here.")
	}
	// What the door acts on must be signed, or somebody on the way could add it.
	for name := range r.Header {
		if name = strings.ToLower(name); strings.HasPrefix(name, "x-amz-") && !slices.Contains(s.headers, name) {
			return nil, refuse("AccessDenied", "The header "+name+" is not signed.")
		}
	}
	return s, nil
}

// Check compares the signature with the one that the secret of the token gives. A bearer token has none: whoever holds the token
// could make the signature, so it would prove nothing more.
func (s *Signed) Check(r *http.Request) error {
	if s.bearer {
		return nil
	}
	key := sum(sum(sum(sum([]byte("AWS4"+Secret(s.Token)), s.day), Region), "s3"), "aws4_request")
	want := s.seal(key, algorithm, hashOf(canonical(r, s.headers)))
	if !hmac.Equal([]byte(want), []byte(s.signature)) {
		return refuse("SignatureDoesNotMatch", "The signature is wrong. The secret is made from the session token.")
	}
	s.key = key
	return nil
}

// seal signs a text that ends with more, as the request or a piece of its body does.
func (s *Signed) seal(key []byte, kind string, more ...string) string {
	scope := s.day + "/" + Region + "/s3/aws4_request"
	return hex.EncodeToString(sum(key, strings.Join(append([]string{kind, s.at, scope}, more...), "\n")))
}

func hashOf(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}

func canonical(r *http.Request, signed []string) string {
	var b strings.Builder
	b.WriteString(r.Method + "\n" + encode(r.URL.Path, true) + "\n")
	var query []string
	for name, values := range r.URL.Query() {
		for _, v := range values {
			query = append(query, encode(name, false)+"="+encode(v, false))
		}
	}
	slices.Sort(query)
	b.WriteString(strings.Join(query, "&") + "\n")
	for _, name := range signed {
		b.WriteString(name + ":" + value(r, name) + "\n")
	}
	b.WriteString("\n" + strings.Join(signed, ";") + "\n" + r.Header.Get("X-Amz-Content-Sha256"))
	return b.String()
}

// value is a header as it is signed. Go takes two of them out of the header map.
func value(r *http.Request, name string) string {
	switch name {
	case "host":
		return r.Host
	case "content-length":
		if v := r.Header.Get("Content-Length"); v == "" && r.ContentLength >= 0 {
			return itoa(r.ContentLength)
		}
	case "transfer-encoding":
		return strings.Join(r.TransferEncoding, ",")
	}
	all := slices.Clone(r.Header.Values(name))
	for i, v := range all {
		all[i] = strings.Join(strings.Fields(v), " ")
	}
	return strings.Join(all, ",")
}

// encode writes a text as the signature wants it: every byte but letters, digits and -._~ as %XX, and the slash only in a path.
func encode(s string, path bool) string {
	const hexes = "0123456789ABCDEF"
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-._~", c) >= 0 || path && c == '/' {
			b.WriteByte(c)
		} else {
			b.Write([]byte{'%', hexes[c>>4], hexes[c&15]})
		}
	}
	return b.String()
}
