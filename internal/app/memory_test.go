package app

import (
	"math"
	"runtime/debug"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
)

func TestMemoryLimit(t *testing.T) {
	const machine = "MemTotal:       16374784 kB\nMemFree: 1 kB\n"
	const (
		v2 = "sys/fs/cgroup/memory.max"
		v1 = "sys/fs/cgroup/memory/memory.limit_in_bytes"
	)
	for name, c := range map[string]struct {
		files map[string]string
		want  int64
	}{
		"version 2 in a container":   {map[string]string{"proc/self/cgroup": "0::/\n", v2: "402653184\n"}, 384 << 20},
		"version 1":                  {map[string]string{v1: "1073741824\n"}, 1 << 30},
		"version 1, own group":       {map[string]string{"proc/self/cgroup": "5:cpu:/a\n4:memory:/b\n", "sys/fs/cgroup/memory/b/memory.limit_in_bytes": "1000\n"}, 1000},
		"own group below the root":   {map[string]string{"proc/self/cgroup": "0::/system.slice/x.scope\n", "sys/fs/cgroup/system.slice/x.scope/memory.max": "2000\n"}, 2000},
		"a group above is smaller":   {map[string]string{"proc/self/cgroup": "0::/a/b\n", "sys/fs/cgroup/a/b/memory.max": "max\n", "sys/fs/cgroup/a/memory.max": "3000\n"}, 3000},
		"a host path in a container": {map[string]string{"proc/self/cgroup": "0::/kubepods/pod1/abc\n", v2: "4000\n"}, 4000},
		"a path that climbs out":     {map[string]string{"proc/self/cgroup": "0::/../x\n", v2: "4000\n"}, 4000},
		"no file":                    {map[string]string{}, 0},
		"max":                        {map[string]string{v2: "max\n"}, 0},
		"version 1 without a limit":  {map[string]string{v1: "9223372036854771712\n"}, 0},
		"more than the machine":      {map[string]string{v2: "17179869184\n"}, 0},
		"nonsense":                   {map[string]string{"proc/self/cgroup": "::::\nx\n", v2: "lots\n", v1: ""}, 0},
		"below zero":                 {map[string]string{v2: "-1\n"}, 0},
		"zero":                       {map[string]string{v2: "0\n"}, 0},
		"too large for a number":     {map[string]string{v2: "99999999999999999999999\n"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			files := fstest.MapFS{"proc/meminfo": {Data: []byte(machine)}}
			for path, text := range c.files {
				files[path] = &fstest.MapFile{Data: []byte(text)}
			}
			assert.Equal(t, c.want, memoryLimit(files))
		})
	}
}

// The sums of a container of 384 MiB and of 1 GiB, with the settings at their defaults, above and below what is left.
func TestShares(t *testing.T) {
	const mb = 1 << 20
	for name, c := range map[string]struct{ limit, stateSet, state, usable, room int64 }{
		"384 MiB":                {384, 512, 48, 224, 176},
		"1 GiB":                  {1024, 512, 128, 784, 656},
		"a small cache of state": {1024, 64, 64, 848, 720},
		"less than the program":  {64, 512, 8, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.state*mb, stateBytes(c.stateSet*mb, c.limit*mb))
			assert.Equal(t, c.usable*mb, usableBytes(c.limit*mb, c.stateSet*mb))
			assert.Equal(t, c.room*mb, roomBytes(c.limit*mb, c.stateSet*mb))
		})
	}
	assert.EqualValues(t, 16*mb, int64(socketMemory))
	assert.EqualValues(t, 512*mb, stateBytes(512*mb, 0), "without a limit the setting")
	assert.EqualValues(t, int64(math.MaxInt64), roomBytes(0, 512*mb), "without a limit no end")
}

func TestStatementsAndIndex(t *testing.T) {
	const mb = 1 << 20
	for name, c := range map[string]struct{ limit, set, statements, index int64 }{
		"no limit":                {0, 1024, 1024, 1024},
		"no limit, a small value": {0, 64, 64, 64},
		"384 MiB, set above":      {384, 1024, 176, 224},
		"384 MiB, set below":      {384, 100, 100, 224},
		"1 GiB, set above":        {1024, 1024, 656, 784},
		"1 GiB, set below":        {1024, 256, 256, 784},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.statements*mb, statementBytes(c.set*mb, c.limit*mb, 512*mb))
			assert.Equal(t, c.index*mb, indexBytes(c.set*mb, c.limit*mb, 512*mb))
		})
	}
}

func TestBound_SoftLimit(t *testing.T) {
	was := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(was) })
	container := fstest.MapFS{"sys/fs/cgroup/memory.max": {Data: []byte("1000000000\n")}}
	for name, c := range map[string]struct {
		root    fstest.MapFS
		goLimit string
		want    int64
	}{
		"below the limit":    {container, "", 1000000000 - socketMemory - 100000000},
		"GOMEMLIMIT is said": {container, "1GiB", math.MaxInt64},
		"no limit":           {fstest.MapFS{}, "", math.MaxInt64},
	} {
		t.Run(name, func(t *testing.T) {
			debug.SetMemoryLimit(math.MaxInt64)
			(&program{}).bound(c.root, c.goLimit)
			assert.Equal(t, c.want, debug.SetMemoryLimit(-1))
		})
	}
}
