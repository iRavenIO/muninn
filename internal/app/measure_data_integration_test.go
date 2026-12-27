//go:build integration

package app

import (
	"cmp"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	seed   = 11
	themes = 200 // clusters, a few of them large
	parts  = 10  // smaller clusters in each
)

// corpus makes the items: unit vectors in clusters of clusters, as texts on a few themes give them. An item is made
// from the seed and its number alone, so every run has the same. For each query it keeps the exact nearest of the
// items made so far, found by a plain search that shares no code with the service.
type corpus struct {
	dimension int
	centres   [][]float32 // of every part of every theme
	queries   [][]float32
	exact     [][]near
}

type near struct {
	id       string
	distance float64
}

func newCorpus(dimension, queries int) *corpus {
	c := &corpus{dimension: dimension, exact: make([][]near, queries)}
	r := rand.New(rand.NewPCG(seed, uint64(dimension)))
	random := func(length float64) []float32 {
		v := make([]float32, dimension)
		for i := range v {
			v[i] = float32(r.NormFloat64() * length / math.Sqrt(float64(dimension)))
		}
		return v
	}
	for range themes {
		theme := random(1)
		for range parts {
			part := random(0.6)
			for i := range part {
				part[i] += theme[i]
			}
			c.centres = append(c.centres, part)
		}
	}
	for n := range queries {
		c.queries = append(c.queries, c.vector(1<<40+n)) // like an item, and none of them
	}
	return c
}

// vector is the item of this number. Its distance from the centre of its part is half of what a theme is from nothing.
func (c *corpus) vector(n int) []float32 {
	r := rand.New(rand.NewPCG(seed, uint64(n)))
	u := r.Float64()
	centre := c.centres[int(u*u*themes)*parts+r.IntN(parts)] // the square makes some themes much larger than others
	v, length := make([]float32, c.dimension), 0.0
	for i := range v {
		v[i] = centre[i] + float32(r.NormFloat64()*0.5/math.Sqrt(float64(c.dimension)))
		length += float64(v[i]) * float64(v[i])
	}
	for i := range v {
		v[i] /= float32(math.Sqrt(length))
	}
	return v
}

func numbers(b []byte, v []float32) []byte {
	for i, f := range v {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendFloat(b, float64(f), 'g', -1, 32)
	}
	return b
}

// items is the body of an upload of the items from this number on, each with a text of 500 characters and two tags.
func (c *corpus) items(from, count int) []byte {
	vectors := make([][]float32, count)
	var work sync.WaitGroup
	next := make(chan int, count)
	for i := range count {
		next <- i
	}
	close(next)
	for range runtime.NumCPU() / 2 {
		work.Go(func() {
			for i := range next {
				vectors[i] = c.vector(from + i)
			}
		})
	}
	work.Wait()
	// Each query by one goroutine.
	for q := range c.queries {
		work.Go(func() {
			for i, v := range vectors {
				c.look(q, "item-"+strconv.Itoa(from+i), v)
			}
		})
	}
	work.Wait()
	b := []byte(`{"items":[`)
	for i, v := range vectors {
		if i > 0 {
			b = append(b, ',')
		}
		text := strings.Repeat(fmt.Sprintf("the text of item %d ", from+i), 500)[:500]
		b = fmt.Appendf(b, `{"id":"item-%d","text":%q,"tags":{"kind":"note","group":%d},"vector":[`, from+i, text, (from+i)%10)
		b = append(numbers(b, v), "]}"...)
	}
	return append(b, "]}"...)
}

func (c *corpus) look(q int, id string, v []float32) {
	var sum, x, y float64
	for i, f := range c.queries[q] {
		a, b := float64(f), float64(v[i])
		sum, x, y = sum+a*b, x+a*a, y+b*b
	}
	n := near{id, 1 - sum/math.Sqrt(x*y)}
	at, _ := slices.BinarySearchFunc(c.exact[q], n, func(a, b near) int {
		return cmp.Or(cmp.Compare(a.distance, b.distance), cmp.Compare(a.id, b.id))
	})
	if at < nearestK {
		c.exact[q] = slices.Insert(c.exact[q], at, n)
		c.exact[q] = c.exact[q][:min(len(c.exact[q]), nearestK)]
	}
}

func (c *corpus) query(n, k int) []byte {
	return fmt.Appendf(numbers([]byte(`{"vector":[`), c.queries[n]), `],"k":%d}`, k)
}

// recall is the part of the exact nearest that is among got.
func (c *corpus) recall(n int, got []string) float64 {
	found := 0
	for _, x := range c.exact[n] {
		if slices.Contains(got, x.id) {
			found++
		}
	}
	return float64(found) / float64(len(c.exact[n]))
}

// measured is what one step of one run gave. Times are in milliseconds, memory and sizes in bytes.
type measured struct {
	Dimension    int       `json:"dimension"`
	Items        int       `json:"items"`
	SegmentItems int       `json:"segment_items"`
	CacheMB      int       `json:"cache_mb"`
	At           string    `json:"at"`
	LoadBefore   float64   `json:"load_before"`
	LoadAfter    float64   `json:"load_after"`
	Upload       []float64 `json:"upload"`
	UploadPeak   int64     `json:"upload_peak"`
	Before       int       `json:"before"` // segments before and after the merging
	After        int       `json:"after"`
	Merges       int       `json:"merges"`
	MergeMS      float64   `json:"merge"`
	MergePeak    int64     `json:"merge_peak"`
	During       []float64 `json:"during"` // queries while it merged
	First        []float64 `json:"first"`
	Later        []float64 `json:"later"`
	Fetch        []float64 `json:"fetch"`
	QueryPeak    int64     `json:"query_peak"`
	Segments     int       `json:"segments"`
	Bytes        int64     `json:"bytes"`
	Stored       int64     `json:"stored"`
	Recall       float64   `json:"recall"`
	// Late is how many queries were not answered within the time of a request.
	Late int `json:"late"`
	// The time of all processors that the service took: for an upload, for the merging, for a query.
	UploadCPU float64   `json:"upload_cpu"`
	MergeCPU  float64   `json:"merge_cpu"`
	FirstCPU  []float64 `json:"first_cpu"`
	QueryCPU  float64   `json:"query_cpu"`

	recalls []float64 // of every answer
}

// part is the value below which this share of the values lies.
func part(all []float64, share float64) float64 {
	s := slices.Sorted(slices.Values(all))
	return s[min(int(share*float64(len(s))), len(s)-1)]
}

// measureTables are those of docs/measurements.md: for each step the median of the runs, and the lowest and highest run.
func measureTables(rows []measured) string {
	type step struct{ dimension, items, segmentItems, cacheMB int }
	by := map[step][]measured{}
	for _, r := range rows {
		k := step{r.Dimension, r.Items, r.SegmentItems, r.CacheMB}
		by[k] = append(by[k], r)
	}
	var steps []step
	low, high := math.Inf(1), 0.0
	for k, runs := range by {
		steps = append(steps, k)
		for _, r := range runs {
			low, high = min(low, r.LoadBefore, r.LoadAfter), max(high, r.LoadBefore, r.LoadAfter)
		}
	}
	slices.SortFunc(steps, func(a, b step) int {
		return cmp.Or(a.dimension-b.dimension, a.items-b.items, a.segmentItems-b.segmentItems, b.cacheMB-a.cacheMB)
	})
	ms := func(v float64) string {
		switch {
		case v < 10:
			return fmt.Sprintf("%.1f ms", v)
		case v < 1000:
			return fmt.Sprintf("%.0f ms", v)
		}
		return fmt.Sprintf("%.1f s", v/1000)
	}
	mb := func(v float64) string { return fmt.Sprintf("%.0f MB", v/(1<<20)) }
	// cell is the median of what f gives for each run, with the lowest and the highest if they are not the same.
	cell := func(runs []measured, show func(float64) string, f func(measured) []float64, share float64) string {
		var all []float64
		for _, r := range runs {
			if v := f(r); len(v) > 0 {
				all = append(all, part(v, share))
			}
		}
		if len(all) == 0 {
			return "none"
		}
		middle, from, to := show(part(all, 0.5)), show(slices.Min(all)), show(slices.Max(all))
		if from == to {
			return middle
		}
		return fmt.Sprintf("%s (%s to %s)", middle, from, to)
	}
	one := func(f func(measured) float64) func(measured) []float64 {
		return func(r measured) []float64 { return []float64{f(r)} }
	}
	merged := func(f func(measured) float64) func(measured) []float64 {
		return func(r measured) []float64 {
			if r.Merges == 0 {
				return nil
			}
			return []float64{f(r)}
		}
	}
	plain := func(v float64) string { return fmt.Sprintf("%.0f", v) }
	var q, w strings.Builder
	q.WriteString("| Numbers | Items | `segment_items` | `cache_mb` | Runs | Segments | First query | Later: median | Later: slowest tenth from | Fetching alone | Processor time of a later one | Memory of `data` | Not in time | Recall at 10 |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	w.WriteString("| Numbers | Items | `segment_items` | `cache_mb` | 500 items: median | Slowest tenth from | Processor time | Memory of `data` | Merging: segments | Merges | Time | Processor time | Memory of `index` | A query meanwhile | Bytes for an item | In the store |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, k := range steps {
		runs := by[k]
		head := fmt.Sprintf("| %d | %d | %d | %d ", k.dimension, k.items, k.segmentItems, k.cacheMB)
		fmt.Fprintf(&q, "%s| %d | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", head, len(runs),
			cell(runs, plain, one(func(r measured) float64 { return float64(r.Segments) }), 0),
			cell(runs, ms, func(r measured) []float64 { return r.First }, 0.5),
			cell(runs, ms, func(r measured) []float64 { return r.Later }, 0.5),
			cell(runs, ms, func(r measured) []float64 { return r.Later }, 0.9),
			cell(runs, ms, func(r measured) []float64 { return r.Fetch }, 0.5),
			cell(runs, ms, one(func(r measured) float64 { return r.QueryCPU }), 0),
			cell(runs, mb, one(func(r measured) float64 { return float64(r.QueryPeak) }), 0),
			cell(runs, plain, one(func(r measured) float64 { return float64(r.Late) }), 0),
			cell(runs, func(v float64) string { return fmt.Sprintf("%.3f", v) }, one(func(r measured) float64 { return r.Recall }), 0))
		fmt.Fprintf(&w, "%s| %s | %s | %s | %s | %s to %s | %s | %s | %s | %s | %s | %s | %s |\n", head,
			cell(runs, ms, func(r measured) []float64 { return r.Upload }, 0.5),
			cell(runs, ms, func(r measured) []float64 { return r.Upload }, 0.9),
			cell(runs, ms, func(r measured) []float64 {
				if r.UploadCPU == 0 {
					return nil
				}
				return []float64{r.UploadCPU}
			}, 0),
			cell(runs, mb, one(func(r measured) float64 { return float64(r.UploadPeak) }), 0),
			cell(runs, plain, merged(func(r measured) float64 { return float64(r.Before) }), 0),
			cell(runs, plain, merged(func(r measured) float64 { return float64(r.After) }), 0),
			cell(runs, plain, one(func(r measured) float64 { return float64(r.Merges) }), 0),
			cell(runs, ms, merged(func(r measured) float64 { return r.MergeMS }), 0),
			cell(runs, ms, merged(func(r measured) float64 { return r.MergeCPU }), 0),
			cell(runs, mb, merged(func(r measured) float64 { return float64(r.MergePeak) }), 0),
			cell(runs, ms, func(r measured) []float64 { return r.During }, 0.5),
			cell(runs, plain, one(func(r measured) float64 { return float64(r.Bytes) / float64(r.Items) }), 0),
			cell(runs, mb, one(func(r measured) float64 { return float64(r.Stored) }), 0))
	}
	return fmt.Sprintf("Load average of the machine: %.0f to %.0f.\n\n%s\n%s", low, high, q.String(), w.String())
}
