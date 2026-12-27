// Package show has what the routes of more than one service say in the same words.
package show

import (
	"slices"

	"github.com/iRavenIO/muninn/internal/domain"
)

// TimeForm is how every route writes a time.
const TimeForm = "2006-01-02T15:04:05.000Z"

// File is what a route says of a file.
type File struct {
	ID        string   `json:"id"`
	Path      string   `json:"path"`
	Kind      string   `json:"kind"`
	MediaType string   `json:"media_type"`
	Version   int      `json:"version"`
	Size      int64    `json:"size"`
	SHA256    string   `json:"sha256"`
	ChangedAt string   `json:"changed_at"`
	ChangedBy string   `json:"changed_by"`
	DeletedAt *string  `json:"deleted_at"`
	Tags      []string `json:"tags"`
}

// Of shows f as of the version n, or as of its newest if n is not there.
func Of(f *domain.File, n int) File {
	v := f.Versions[len(f.Versions)-1]
	if i := slices.IndexFunc(f.Versions, func(v domain.Version) bool { return v.N == n }); i >= 0 {
		v = f.Versions[i]
	}
	out := File{ID: f.ID, Path: f.Path, Kind: f.Kind, MediaType: f.MediaType, Version: v.N, Size: v.Size, SHA256: v.SHA256,
		ChangedAt: v.At.UTC().Format(TimeForm), ChangedBy: v.Author, Tags: append([]string{}, f.Tags...)}
	if f.DeletedAt != nil {
		at := f.DeletedAt.UTC().Format(TimeForm)
		out.DeletedAt = &at
	}
	return out
}
