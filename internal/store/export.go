package store

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/logx"
)

// packedFile is one file of an archive: its name there and the version that is sent.
type packedFile struct {
	name    string
	version domain.Version
}

// inside makes a path of a space a name that stays in the folder it is unpacked in on every system: a backslash
// separates folders on some, and a drive letter starts at the root there.
func inside(path string) string {
	name := strings.ReplaceAll(path, `\`, "%5C")
	if len(name) > 1 && name[1] == ':' {
		name = name[:1] + "%3A" + name[2:]
	}
	return name
}

// packing lists what an archive of the state holds: the newest version of every file that is not in the trash, without
// Muninn's own folder. A name that another has, or that is a folder of another, gets the file's id at its end.
func packing(st *domain.State) []packedFile {
	var files []*domain.File
	folders, taken := map[string]bool{}, map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(st.Files)) {
		f := st.Files[id]
		if f.DeletedAt != nil || strings.HasPrefix(strings.ToLower(f.Path), ".muninn/") {
			continue
		}
		files = append(files, f)
		name := strings.ToLower(inside(f.Path))
		for i := range len(name) {
			if name[i] == '/' {
				folders[name[:i]] = true
			}
		}
	}
	// Those whose name is their path come first: theirs is not taken from them.
	slices.SortStableFunc(files, func(a, b *domain.File) int {
		changed := func(f *domain.File) int {
			if inside(f.Path) == f.Path {
				return 0
			}
			return 1
		}
		return changed(a) - changed(b)
	})
	out := make([]packedFile, len(files))
	for i, f := range files {
		name := inside(f.Path)
		if key := strings.ToLower(name); folders[key] || taken[key] {
			name += "~" + f.ID
		}
		taken[strings.ToLower(name)] = true
		out[i] = packedFile{name, f.Versions[len(f.Versions)-1]}
	}
	slices.SortFunc(out, func(a, b packedFile) int { return strings.Compare(a.name, b.name) })
	return out
}

// opened reads the first bytes of a file before it is promised: what cannot be read at all is told as an error.
func openPacked(ctx context.Context, rd *who.Reader, v domain.Version) (io.Reader, io.Closer, error) {
	body, err := rd.OpenKept(ctx, v)
	if err != nil {
		return nil, nil, err
	}
	b := bufio.NewReaderSize(body, 64<<10)
	if _, err := b.Peek(1); err != nil && err != io.EOF {
		_ = body.Close()
		return nil, nil, err
	}
	return b, body, nil
}

// export streams the space as a compressed tar. It holds one file's buffer at a time, and of the state what it took
// at the start. A fault after the first byte breaks the connection: no archive ends as if it were whole.
func (h *Handlers) export(w http.ResponseWriter, r *http.Request) error {
	release, err := h.exports.take(r.Context(), maxExports)
	if err != nil {
		return err
	}
	defer release()
	rd, err := h.reader(r, who.Opening{Whole: true})
	if err != nil {
		return err
	}
	st, err := rd.State(r.Context())
	if err != nil {
		return err
	}
	at, files := st.Head, packing(st)
	head := func() {
		set := w.Header().Set
		set("Content-Type", "application/gzip")
		set("Content-Disposition", "attachment; filename=muninn-export.tar.gz")
		set("X-Content-Type-Options", "nosniff")
		set("Content-Security-Policy", "default-src 'none'; sandbox")
		set("Cache-Control", "private, no-store")
		set("odin-head", strconv.FormatUint(at, 10))
	}
	if r.Method == http.MethodHead {
		head()
		return nil
	}
	var first io.Reader
	var closer io.Closer
	if len(files) > 0 {
		if first, closer, err = openPacked(r.Context(), rd, files[0].version); err != nil {
			return err
		}
	}
	head()
	zipped := gzip.NewWriter(h.patient(w))
	archive := tar.NewWriter(zipped)
	cut := func() {
		logx.Event(r.Context(), "muninn.export.cut")
		panic(http.ErrAbortHandler) // nothing is closed: the archive has no end
	}
	for i, f := range files {
		body := first
		if i > 0 {
			if body, closer, err = openPacked(r.Context(), rd, f.version); err != nil {
				cut()
			}
		}
		err = archive.WriteHeader(&tar.Header{Format: tar.FormatPAX, Typeflag: tar.TypeReg, Name: f.name,
			Size: f.version.Size, Mode: 0o644, ModTime: f.version.At})
		var n int64
		if err == nil {
			n, err = io.Copy(archive, body)
		}
		_ = closer.Close()
		if err != nil || n != f.version.Size {
			cut()
		}
	}
	if archive.Close() != nil || zipped.Close() != nil {
		cut()
	}
	return nil
}
