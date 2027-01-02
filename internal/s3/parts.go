package s3

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/iRavenIO/muninn/internal/s3/sign"
	"github.com/iRavenIO/muninn/internal/space"
)

// mostNamed is the largest list of parts: 10,000 of them with their check sums.
const mostNamed = 4 << 20

const timeForm = "2006-01-02T15:04:05.000Z"

// post begins an upload in parts, or completes one.
func (h *Handlers) post(w http.ResponseWriter, r *http.Request, s *sign.Signed) error {
	key := r.PathValue("key")
	q := r.URL.Query()
	switch {
	case key != "" && q.Has("uploads"):
		return h.begin(w, r, s, key)
	case key != "" && q.Has("uploadId"):
		return h.complete(w, r, s, key)
	}
	return notSupported("This call is not supported.")
}

func (h *Handlers) begin(w http.ResponseWriter, r *http.Request, s *sign.Signed, key string) error {
	if _, err := asks(r, "uploads"); err != nil {
		return err
	}
	head, err := headOf(r.Header)
	if err != nil {
		return err
	}
	if _, err := h.read(r, s); err != nil {
		return err
	}
	area, err := h.writer(r)
	if err != nil {
		return err
	}
	id, err := area.Begin(r.Context(), key, head)
	if err != nil {
		return err
	}
	answer(w, r, http.StatusOK, struct {
		XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ InitiateMultipartUploadResult"`
		Bucket, Key, UploadId string
	}{Bucket: r.PathValue("space"), Key: key, UploadId: id})
	return nil
}

// read gives a short body whose signature and sums agree.
func (h *Handlers) read(r *http.Request, s *sign.Signed) ([]byte, error) {
	b, err := s.Body(r)
	if err != nil {
		return nil, err
	}
	if b.Size > mostNamed {
		return nil, refuse(http.StatusBadRequest, "EntityTooLarge", "The body is too large.")
	}
	return io.ReadAll(b)
}

func (h *Handlers) putPart(w http.ResponseWriter, r *http.Request, s *sign.Signed) error {
	q, err := asks(r, "partNumber", "uploadId")
	if err != nil {
		return err
	}
	if r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "" {
		return notSupported("A part has no condition. The call that completes the upload may have one.")
	}
	number, err := strconv.Atoi(q.Get("partNumber"))
	if err != nil {
		return invalid("partNumber")
	}
	body, err := s.Body(r)
	if err != nil {
		return err
	}
	if body.Size > mostPut {
		return refuse(http.StatusBadRequest, "EntityTooLarge", "A part has at most 5 GiB.")
	}
	area, err := h.writer(r)
	if err != nil {
		return err
	}
	from := patient{c: http.NewResponseController(w), from: body, stall: h.stall()}
	tag, err := area.PutPart(r.Context(), r.PathValue("key"), q.Get("uploadId"), number, from, body.Size)
	if err != nil {
		return err
	}
	for name, sum := range body.Sums() {
		w.Header().Set(name, sum)
	}
	w.Header().Set("ETag", `"`+tag+`"`)
	w.WriteHeader(http.StatusOK)
	return nil
}

func (h *Handlers) complete(w http.ResponseWriter, r *http.Request, s *sign.Signed, key string) error {
	q, err := asks(r, "uploadId")
	if err != nil {
		return err
	}
	absent, err := ifAbsent(r)
	if err != nil {
		return err
	}
	for name := range r.Header {
		// Here they are about the object and not about the body. To compare them, every part would have to be read again.
		if algo, ok := strings.CutPrefix(name, "X-Amz-Checksum-"); ok && algo != "Type" && algo != "Algorithm" {
			return notSupported("A check sum of the whole object is not compared. Each part has its own.")
		}
	}
	whole := int64(-1)
	if text := r.Header.Get("X-Amz-Mp-Object-Size"); text != "" {
		if whole, err = strconv.ParseInt(text, 10, 64); err != nil || whole < 0 {
			return refuse(http.StatusBadRequest, "InvalidArgument", "The header x-amz-mp-object-size is wrong.")
		}
	}
	b, err := h.read(r, s)
	if err != nil {
		return err
	}
	var list struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Part    []struct {
			PartNumber int
			ETag       string
		}
	}
	if err := xml.Unmarshal(b, &list); err != nil {
		return refuse(http.StatusBadRequest, "MalformedXML", "The list of the parts cannot be read.")
	}
	var named []space.Part
	for _, p := range list.Part {
		named = append(named, space.Part{Number: p.PartNumber, ETag: strings.Trim(p.ETag, `"`)})
	}
	area, err := h.writer(r)
	if err != nil {
		return err
	}
	tag, _, put, err := area.Complete(r.Context(), key, q.Get("uploadId"), named, whole, absent)
	if err != nil {
		return err
	}
	if !put {
		return refuse(http.StatusPreconditionFailed, "PreconditionFailed", "There is an object with this key.")
	}
	answer(w, r, http.StatusOK, struct {
		XMLName                     xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CompleteMultipartUploadResult"`
		Location, Bucket, Key, ETag string
	}{Location: r.URL.EscapedPath(), Bucket: r.PathValue("space"), Key: key, ETag: `"` + tag + `"`})
	return nil
}

func (h *Handlers) abort(w http.ResponseWriter, r *http.Request) error {
	q, err := asks(r, "uploadId")
	if err != nil {
		return err
	}
	area, err := h.writer(r)
	if err != nil {
		return err
	}
	if err := area.Abort(r.Context(), r.PathValue("key"), q.Get("uploadId")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handlers) parts(w http.ResponseWriter, r *http.Request) error {
	q, err := asks(r, "uploadId", "max-parts", "part-number-marker")
	if err != nil {
		return err
	}
	type part struct {
		PartNumber   int
		LastModified string
		ETag         string
		Size         int64
	}
	out := struct {
		XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListPartsResult"`
		Bucket, Key, UploadId string
		StorageClass          string
		PartNumberMarker      int
		NextPartNumberMarker  int
		MaxParts              int
		IsTruncated           bool
		Part                  []part
	}{Bucket: r.PathValue("space"), Key: r.PathValue("key"), UploadId: q.Get("uploadId"), StorageClass: "STANDARD"}
	if out.MaxParts, err = most(q, "max-parts"); err != nil {
		return err
	}
	if text := q.Get("part-number-marker"); text != "" {
		if out.PartNumberMarker, err = strconv.Atoi(text); err != nil {
			return invalid("part-number-marker")
		}
	}
	area, err := h.reader(r)
	if err != nil {
		return err
	}
	all, err := area.Parts(r.Context(), r.PathValue("key"), out.UploadId)
	if err != nil {
		return err
	}
	all = slices.DeleteFunc(all, func(p space.Part) bool { return p.Number <= out.PartNumberMarker })
	out.IsTruncated = len(all) > out.MaxParts
	for _, p := range all[:min(len(all), out.MaxParts)] {
		out.NextPartNumberMarker = p.Number
		out.Part = append(out.Part, part{p.Number, p.Modified.UTC().Format(timeForm), `"` + p.ETag + `"`, p.Size})
	}
	answer(w, r, http.StatusOK, out)
	return nil
}

func (h *Handlers) uploads(w http.ResponseWriter, r *http.Request) error {
	q, err := asks(r, "uploads", "prefix", "max-uploads", "key-marker", "upload-id-marker", "encoding-type")
	if err != nil {
		return err
	}
	type upload struct {
		Key, UploadId, Initiated, StorageClass string
	}
	out := struct {
		XMLName            xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListMultipartUploadsResult"`
		Bucket             string
		KeyMarker          string
		UploadIdMarker     string
		NextKeyMarker      string `xml:",omitempty"`
		NextUploadIdMarker string `xml:",omitempty"`
		Prefix             string
		EncodingType       string `xml:",omitempty"`
		MaxUploads         int
		IsTruncated        bool
		Upload             []upload
	}{Bucket: r.PathValue("space"), EncodingType: q.Get("encoding-type")}
	if out.EncodingType != "" && out.EncodingType != "url" {
		return invalid("encoding-type")
	}
	show := shown(out.EncodingType)
	out.KeyMarker, out.UploadIdMarker, out.Prefix = show(q.Get("key-marker")), q.Get("upload-id-marker"), show(q.Get("prefix"))
	if out.MaxUploads, err = most(q, "max-uploads"); err != nil {
		return err
	}
	area, err := h.reader(r)
	if err != nil {
		return err
	}
	all, err := area.Uploads(r.Context(), q.Get("prefix"))
	if err != nil {
		return err
	}
	all = slices.DeleteFunc(all, func(u space.Upload) bool { return !after(u, q) })
	out.IsTruncated = len(all) > out.MaxUploads
	for _, u := range all[:min(len(all), out.MaxUploads)] {
		out.Upload = append(out.Upload, upload{show(u.Key), u.ID, u.Began.UTC().Format(timeForm), "STANDARD"})
		if out.IsTruncated {
			out.NextKeyMarker, out.NextUploadIdMarker = show(u.Key), u.ID
		}
	}
	answer(w, r, http.StatusOK, out)
	return nil
}

// after tells whether an upload comes behind the markers of a list. Without an id the marker stands behind all uploads of its key.
func after(u space.Upload, q url.Values) bool {
	key, id := q.Get("key-marker"), q.Get("upload-id-marker")
	return u.Key > key || u.Key == key && id != "" && u.ID > id
}
