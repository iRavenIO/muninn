package s3

import (
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

type listed struct {
	XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name                  string
	Prefix                string
	Delimiter             string `xml:",omitempty"`
	StartAfter            string `xml:",omitempty"`
	EncodingType          string `xml:",omitempty"`
	KeyCount              int
	MaxKeys               int
	IsTruncated           bool
	ContinuationToken     string `xml:",omitempty"`
	NextContinuationToken string `xml:",omitempty"`
	Contents              []listedObject
	CommonPrefixes        []listedFolder
}

type listedObject struct {
	Key          string
	LastModified string
	ETag         string
	Size         int64
	StorageClass string
}

type listedFolder struct{ Prefix string }

func (h *Handlers) list(w http.ResponseWriter, r *http.Request, q url.Values) error {
	out := listed{Name: r.PathValue("space"), Prefix: q.Get("prefix"), Delimiter: q.Get("delimiter"), StartAfter: q.Get("start-after"),
		EncodingType: q.Get("encoding-type"), ContinuationToken: q.Get("continuation-token")}
	for _, name := range []string{"prefix", "start-after"} {
		if !utf8.ValidString(q.Get(name)) {
			return invalid(name)
		}
	}
	if out.Delimiter != "" && out.Delimiter != "/" {
		return notSupported("The only delimiter is a slash.")
	}
	if out.EncodingType != "" && out.EncodingType != "url" {
		return invalid("encoding-type")
	}
	var err error
	if out.MaxKeys, err = most(q, "max-keys"); err != nil {
		return err
	}
	after := out.StartAfter
	if out.ContinuationToken != "" {
		b, err := base64.RawURLEncoding.DecodeString(out.ContinuationToken)
		if err != nil {
			return invalid("continuation-token")
		}
		after = string(b)
	}
	area, err := h.reader(r)
	if err != nil {
		return err
	}
	page, err := area.List(r.Context(), out.Prefix, out.Delimiter != "", after, out.MaxKeys)
	if err != nil {
		return err
	}
	show := shown(out.EncodingType)
	for _, o := range page.Objects {
		out.Contents = append(out.Contents, listedObject{Key: show(o.Key), LastModified: o.Modified.UTC().Format(timeForm),
			ETag: `"` + o.ETag + `"`, Size: o.Size, StorageClass: "STANDARD"})
	}
	for _, f := range page.Folders {
		out.CommonPrefixes = append(out.CommonPrefixes, listedFolder{show(f)})
	}
	out.KeyCount = len(page.Objects) + len(page.Folders)
	if out.IsTruncated = page.More; page.More {
		out.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(page.Last))
	}
	out.Prefix, out.Delimiter, out.StartAfter = show(out.Prefix), show(out.Delimiter), show(out.StartAfter)
	answer(w, r, http.StatusOK, out)
	return nil
}

// most reads how many entries a page may have.
func most(q url.Values, name string) (int, error) {
	text := q.Get(name)
	if text == "" {
		return mostKeys, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < 0 {
		return 0, invalid(name)
	}
	return min(n, mostKeys), nil
}

// shown gives what writes a key into a list. XML cannot hold every key, so a client can ask for them in the form of an address.
func shown(encoding string) func(string) string {
	if encoding == "" {
		return func(s string) string { return s }
	}
	return func(s string) string { return strings.NewReplacer("+", "%20", "%2F", "/").Replace(url.QueryEscape(s)) }
}
