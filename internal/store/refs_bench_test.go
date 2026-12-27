package store

import (
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// large is a space of n notes: each points at the first, every hundredth at "hub2" and, with open, at nothing.
func large(b *testing.B, n int, everyOpen int) (*domain.State, []string) {
	st := domain.NewState()
	at := time.Now()
	var all []string
	for i := range n {
		id := ids.New(domain.FilePrefix)
		f := &domain.File{ID: id, Path: "d" + strconv.Itoa(i%100) + "/n" + strconv.Itoa(i) + ".md", Kind: domain.KindNote,
			Versions: []domain.Version{{N: 1, Object: "v/" + id + "/1-00000000", At: at}}}
		if i > 0 {
			f.Refs = []domain.Ref{{How: domain.RefLink, To: all[0], Name: "n0"}}
		}
		if i%100 == 1 {
			f.Refs = append(f.Refs, domain.Ref{How: domain.RefLink, To: all[1%len(all)], Name: "x"})
		}
		if i%everyOpen == 0 {
			f.Refs = append(f.Refs, domain.Ref{How: domain.RefLink, Name: "nothing" + strconv.Itoa(i)})
		}
		require.NoError(b, st.Add(f))
		all = append(all, id)
	}
	return st, all
}

// What a page of references costs: go test -run '^$' -bench Refs -benchtime 20x ./internal/store
func BenchmarkRefs_100000Files(b *testing.B) {
	st, all := large(b, 100_000, 100)
	everyOpen, _ := large(b, 100_000, 1)
	r := httptest.NewRequest("GET", "/?limit=50", nil)
	page := func(st *domain.State, ids func() []string) func(b *testing.B) {
		return func(b *testing.B) {
			for b.Loop() {
				_, _, err := window(r, st, ids())
				require.NoError(b, err)
			}
		}
	}
	b.Run("backlinks_of_a_file_with_1000", page(st, func() []string { return st.Backlinks(all[1]) }))
	b.Run("backlinks_of_a_file_with_all", page(st, func() []string { return st.Backlinks(all[0]) }))
	b.Run("open_1000_files", page(st, st.OpenFiles))
	b.Run("open_all_files", page(everyOpen, everyOpen.OpenFiles))
	b.Run("walk_of_every_file", func(b *testing.B) {
		for b.Loop() {
			n := 0
			for _, f := range st.Files {
				for _, ref := range f.Refs {
					if ref.To == all[1] {
						n++
					}
				}
			}
		}
	})
	b.Run("apply_one_note", func(b *testing.B) {
		id := ids.New(domain.FilePrefix)
		c := domain.Commit{V: 1, Number: st.Head + 1, At: time.Now().UTC().Format(domain.TimeForm), Writer: "w",
			Changes: []domain.Entry{{Op: domain.OpPut, File: id, Path: "new.md", Kind: domain.KindNote, Version: 1,
				Object: "v/" + id + "/1-00000000", Refs: []domain.Ref{{How: domain.RefLink, Name: "n5"}}}}}
		for b.Loop() {
			require.NoError(b, st.Clone().Apply(c))
		}
	})
	b.Run("apply_one_note_to_the_file_all_point_at", func(b *testing.B) {
		id := ids.New(domain.FilePrefix)
		c := domain.Commit{V: 1, Number: st.Head + 1, At: time.Now().UTC().Format(domain.TimeForm), Writer: "w",
			Changes: []domain.Entry{{Op: domain.OpPut, File: id, Path: "new2.md", Kind: domain.KindNote, Version: 1,
				Object: "v/" + id + "/1-00000000", Refs: []domain.Ref{{How: domain.RefLink, Name: "n0"}}}}}
		for b.Loop() {
			require.NoError(b, st.Clone().Apply(c))
		}
	})
}
