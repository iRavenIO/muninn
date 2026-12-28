package app

import (
	"context"
	"io/fs"
	"math"
	"path"
	"runtime/debug"
	runtimemetrics "runtime/metrics"
	"strconv"
	"strings"

	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/logx"
)

const (
	// baseMemory is what the program itself takes, beside its statements and the cache of states. In a container of
	// 384 MiB a service that answered one search at a time, for which 54 MiB were counted, held 116 MiB
	// (docs/measurements.md).
	baseMemory = 64 << 20
	// spareMemory is how many empty pieces of SQLite's files a process keeps.
	spareMemory = 32 << 20
	// headroomPart is the part of the limit that `data` leaves for the garbage collector: one of so many. With a
	// fourth, in a container of 1 GiB and 8 searches at once, Go held 633 MiB for 187 MiB of live data, far below its
	// soft limit, and the service never passed 648 MiB (run 52204773138): a search is counted at more than twice what
	// lives of it. An eighth keeps writes to larger tables possible in a small container.
	headroomPart = 8
	// restPart is the part of the limit that the soft limit of Go leaves, with the sockets, to what is not Go's.
	restPart = 10
)

// memoryLimit is the memory that the container of the process may take, in bytes, or 0 for no limit. root is the root
// of the file system. A limit is that of the process's own cgroup or of one above it, the smallest of them: in a
// Kubernetes container that is the file at the root of the tree. A number that is not below the memory of the machine
// is no limit.
func memoryLimit(root fs.FS) int64 {
	read := func(name string) string {
		b, _ := fs.ReadFile(root, name)
		return strings.TrimSpace(string(b))
	}
	own2, own1 := "/", "/"
	for line := range strings.Lines(read("proc/self/cgroup")) {
		// hierarchy:controllers:path; version 2 is the hierarchy 0 without controllers.
		f := strings.SplitN(strings.TrimSpace(line), ":", 3)
		switch {
		case len(f) != 3:
		case f[0] == "0" && f[1] == "":
			own2 = f[2]
		case strings.Contains(","+f[1]+",", ",memory,"):
			own1 = f[2]
		}
	}
	below := int64(math.MaxInt64)
	for line := range strings.Lines(read("proc/meminfo")) {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "MemTotal:" {
			if kb, err := strconv.ParseInt(f[1], 10, 64); err == nil && kb > 0 && kb < math.MaxInt64>>10 {
				below = kb << 10
			}
		}
	}
	limit := int64(0)
	look := func(tree, own, file string) {
		// Clean keeps a path that climbs out of the tree at its root.
		for dir := path.Clean("/" + own); ; dir = path.Dir(dir) {
			n, err := strconv.ParseInt(read(path.Join(tree, dir, file)), 10, 64)
			if err == nil && n > 0 && n < below && (limit == 0 || n < limit) {
				limit = n
			}
			if dir == "/" {
				return
			}
		}
	}
	look("sys/fs/cgroup", own2, "memory.max")
	look("sys/fs/cgroup/memory", own1, "memory.limit_in_bytes")
	return limit
}

// The shares of the memory of a container. All of them leave everything as it is set when there is no limit, which is
// a limit of 0.

// stateBytes is the memory for the cache of states: what is set, at most an eighth of the limit.
func stateBytes(set, limit int64) int64 {
	if limit == 0 {
		return set
	}
	return min(set, limit/8)
}

// usableBytes is what the limit leaves for the work of a service: beside the program, the cache of states, the buffers
// of the connections to the object store and the spare pieces.
func usableBytes(limit, stateSet int64) int64 {
	if limit == 0 {
		return math.MaxInt64
	}
	return max(limit-baseMemory-stateBytes(stateSet, limit)-socketMemory-spareMemory, 0)
}

// roomBytes is the most that one request of the service `data` may take with its body, and what all of them share. The
// garbage that Go has not collected yet comes on top of what is counted.
func roomBytes(limit, stateSet int64) int64 {
	if limit == 0 {
		return math.MaxInt64
	}
	return max(usableBytes(limit, stateSet)-limit/headroomPart, 0)
}

// statementBytes is what all statements and searches of the service `data` share: what is set, and no more than there
// is room for.
func statementBytes(set, limit, stateSet int64) int64 {
	return min(set, roomBytes(limit, stateSet))
}

// indexBytes is the memory of the service `index`. It answers no statements and does one work at a time, so in a
// container it has all that is usable. Without a limit it takes what is set.
func indexBytes(set, limit, stateSet int64) int64 {
	if limit == 0 {
		return set
	}
	return usableBytes(limit, stateSet)
}

// The settings are read at each use: they can change while the service runs, the limit stays.
func (p *program) mb(name string) int64 { return p.settings.Int(name) << 20 }

func (p *program) stateMemory() int64 { return stateBytes(p.mb("muninn.state.cache_mb"), p.limit) }

func (p *program) room() int64 { return roomBytes(p.limit, p.mb("muninn.state.cache_mb")) }

func (p *program) statementMemory() int64 {
	return statementBytes(p.mb("muninn.sql.cache_mb"), p.limit, p.mb("muninn.state.cache_mb"))
}

func (p *program) indexMemory() int64 {
	return indexBytes(p.mb("muninn.sql.cache_mb"), p.limit, p.mb("muninn.state.cache_mb"))
}

// bound reads the limit of the container, and has the garbage collector act before the system does, unless goLimit,
// which is GOMEMLIMIT, says something else.
func (p *program) bound(root fs.FS, goLimit string) {
	if p.limit = memoryLimit(root); p.limit == 0 {
		return
	}
	sqlbox.KeepSpare(spareMemory)
	if goLimit == "" {
		debug.SetMemoryLimit(p.limit - socketMemory - p.limit/restPart)
	}
}

// sayMemory writes to the log the room that a limit leaves, in MB.
func (p *program) sayMemory(ctx context.Context) {
	if p.limit != 0 {
		room := p.room()
		if p.service == "index" {
			room = p.indexMemory()
		}
		logx.Event(ctx, "memory.room", logx.Count(int(room>>20)))
	}
}

// memoryGauges says where the memory of the process is: what Go has from the system and what of it holds objects, and
// what the files of SQLite take of that, in use and spare. The memory of the connections is not Go's.
func memoryGauges(m *httpx.Metrics) {
	read := func(names ...string) float64 {
		samples := make([]runtimemetrics.Sample, len(names))
		for i, n := range names {
			samples[i].Name = "/memory/classes/" + n + ":bytes"
		}
		runtimemetrics.Read(samples)
		sum := float64(samples[0].Value.Uint64())
		for _, s := range samples[1:] {
			sum -= float64(s.Value.Uint64())
		}
		return sum
	}
	m.Gauge("muninn_memory_go_bytes", func() float64 { return read("total", "heap/released") })
	m.Gauge("muninn_memory_live_bytes", func() float64 {
		sample := []runtimemetrics.Sample{{Name: "/gc/heap/live:bytes"}}
		runtimemetrics.Read(sample)
		return float64(sample[0].Value.Uint64())
	})
	m.Gauge("muninn_memory_heap_objects_bytes", func() float64 { return read("heap/objects") })
	m.Gauge("muninn_memory_files_bytes", func() float64 { return float64(sqlbox.InUse()) })
	m.Gauge("muninn_memory_spare_bytes", func() float64 { return float64(sqlbox.Spare()) })
}
