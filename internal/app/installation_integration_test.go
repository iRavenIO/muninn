//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/index"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/instance"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// natsServer is the release the development stack runs. The stack's own has one account for all, and the tests may not
// change it, so this one is a program of the test, as in odin/pkg/queue.
const natsServer = "github.com/nats-io/nats-server/v2@v2.12.0"

// accounts starts a server with an account for each name and gives the addresses.
func accounts(t *testing.T, names ...instance.Name) map[instance.Name]string {
	t.Helper()
	dir := t.TempDir()
	program := filepath.Join(dir, "nats-server")
	// The module is not in go.mod, because only this test runs it. One that was fetched before needs no network.
	out, err := exec.Command("go", "mod", "download", "-json", natsServer).Output()
	require.NoError(t, err, string(out))
	var module struct{ Dir string }
	require.NoError(t, json.Unmarshal(out, &module))
	build := exec.Command("go", "build", "-C", module.Dir, "-o", program, ".")
	build.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=readonly")
	out, err = build.CombinedOutput()
	require.NoError(t, err, string(out))
	address := freeAddress(t)

	urls, conf := map[instance.Name]string{}, &strings.Builder{}
	_, _ = fmt.Fprintf(conf, "listen: %q\njetstream { store_dir: %q, max_file_store: %d }\naccounts {\n", address,
		filepath.Join(dir, "data"), int64(len(names))*queue.RoomNeeded())
	for _, n := range names {
		password := ids.New("tst")
		_, _ = fmt.Fprintf(conf, "  %s { jetstream { max_file: %d }, users: [{user: %s, password: %s}] }\n", n, queue.RoomNeeded(), n, password)
		urls[n] = "nats://" + n.String() + ":" + password + "@" + address
	}
	conf.WriteString("}\n")
	file := filepath.Join(dir, "nats.conf")
	require.NoError(t, os.WriteFile(file, []byte(conf.String()), 0o600))
	server := exec.Command(program, "-c", file)
	require.NoError(t, server.Start())
	t.Cleanup(func() { _ = server.Process.Kill(); _ = server.Wait() })
	require.Eventually(t, func() bool {
		c, err := net.Dial("tcp", address)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	}, 30*time.Second, 50*time.Millisecond)
	return urls
}

// cacheUser makes a user of the cache who may touch the keys of the name and nothing else, and gives its address.
func cacheUser(t *testing.T, stack *testkit.Env, name instance.Name) string {
	t.Helper()
	ctx := context.Background()
	address, password := stack.Var("ODIN_CACHE_URL"), ids.New("tst")
	o, err := redis.ParseURL(address)
	require.NoError(t, err)
	admin := redis.NewClient(o)
	t.Cleanup(func() {
		assert.NoError(t, admin.Do(ctx, "ACL", "DELUSER", name.String()).Err())
		_ = admin.Close()
	})
	rule := []any{"ACL", "SETUSER", name.String(), "reset", "resetchannels", "on", ">" + password, "~" + name.CachePrefix() + "*"}
	for _, r := range cache.Rights {
		rule = append(rule, r)
	}
	require.NoError(t, admin.Do(ctx, rule...).Err())
	return strings.Replace(address, "://", "://"+name.String()+":"+password+"@", 1)
}

// under lists the keys that begin with a prefix, as they are kept.
func under(t *testing.T, all cache.Client, prefix string) []string {
	t.Helper()
	got, err := all.Run(context.Background(), cache.NewScript("return redis.call('KEYS', ARGV[1])"), nil, prefix+"*")
	require.NoError(t, err)
	var out []string
	for _, k := range got.([]any) {
		out = append(out, k.(string))
	}
	slices.Sort(out)
	return out
}

func freshName(t *testing.T) instance.Name {
	t.Helper()
	id := ids.New("tst")
	name, err := instance.Parse("t" + strings.ToLower(id[len(id)-14:]))
	require.NoError(t, err)
	return name
}

// Two installations with one cache and one queue, and with the same tenant and the same user, so that only the name
// and the account keep them apart. Each reaches the stores as the program does, with a user of its own part.
func TestInstallation_TwoOnOneCacheAndOneQueue(t *testing.T) {
	stack := testkit.Stack(t)
	all, tenant, user := stack.Cache(), ids.New("tnt"), ids.New("usr")
	one, two := freshName(t), freshName(t)
	urls := accounts(t, one, two)
	before := under(t, all, product+":")
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)

	// The key service of the stack has the part of dev only. What keeps two names apart there is proved in odin.
	keys, err := sealer.OpenWithTokenFile(stack.Var("ODIN_KEYSERVICE_URL"), stack.KeyServiceTokenFile(), stack.Name())
	require.NoError(t, err)
	type side struct {
		*program
		name   instance.Name
		js     jetstream.JetStream
		space  *space.Space
		alerts alert.Teller
		lock   *space.CacheLock
	}
	start := func(name instance.Name, products []string) *side {
		t.Cleanup(func() {
			for _, k := range under(t, all, name.CachePrefix()) {
				assert.NoError(t, all.Del(context.Background(), k))
			}
		})
		p := &program{service: "index", boot: boot{name: name, baseURL: "https://muninn.test", tenant: tenant, dbURL: stack.Var("ODIN_MUNINN_DB_URL"),
			cacheURL: cacheUser(t, stack, name), queueURL: urls[name], keyURL: stack.Var("ODIN_KEYSERVICE_URL"),
			keyTokenFile: stack.KeyServiceTokenFile(), vorDir: t.TempDir(), vorTokenFile: "/none"}}
		t.Cleanup(p.close)
		require.NoError(t, p.open())
		require.NoError(t, p.queue.EnsureStreams(ctx, product))
		nc, err := nats.Connect(urls[name])
		require.NoError(t, err)
		t.Cleanup(nc.Close)
		s := &side{program: p, name: name, lock: &space.CacheLock{Cache: p.cache, Clock: clock.System{}},
			alerts: alert.Teller{Cache: p.cache, Queue: p.queue, Clock: clock.System{}}}
		s.js, err = jetstream.New(nc)
		require.NoError(t, err)
		_, err = s.js.Stream(ctx, "TRACE")
		require.ErrorIs(t, err, jetstream.ErrStreamNotFound, "only Saga reads it")

		// Each has a bucket of its own; here a tenant of the test's own stands for it.
		was := stack.Tenant
		stack.Tenant = ids.New("tnt")
		objects := stack.Blob(product)
		stack.Tenant = was
		t.Cleanup(func() { emptied(t, objects) })
		holder := seal.NewKeys(keys, clock.System{}, func() time.Duration { return time.Hour })
		yes := func() bool { return true }
		id, err := space.NewID(tenant, user)
		require.NoError(t, err)
		h, err := (&space.Creator{Objects: objects, Keys: holder, Clock: clock.System{}, Conditional: yes, Lock: s.lock.Take}).Create(ctx, id)
		require.NoError(t, err)
		s.space = (&space.Spaces{Objects: objects, Cache: p.cache, Queue: p.queue, Keys: holder, Clock: clock.System{}, Conditional: yes, Lock: s.lock.Take,
			Limits:     func(bool) space.Limits { return space.Limits{SpaceBytes: 1 << 30, FileBytes: 1 << 20} },
			CacheBytes: func() int64 { return 1 << 30 }, Hold: func() time.Duration { return time.Hour }}).Space(id, h)

		setEntry(t, p.cache, cache.Key("odin", "install"), map[string]any{"v": 1, "state": "installed", "tenant": tenant, "products": products})
		setEntry(t, p.cache, cache.Key("odin", "settings", product), map[string]any{"v": 1,
			"values": map[string]any{"muninn.embed.name": map[string]any{"value": "emb-" + name.String(), "version": 1}}})
		require.NoError(t, p.settings.Start(ctx, p.cache, p.queue))
		require.Eventually(t, p.settings.Ready, 30*time.Second, 20*time.Millisecond)
		p.lookForHuginn(ctx)
		return s
	}
	north := start(one, []string{"heimdall", "odin", "muninn"})
	south := start(two, []string{"heimdall", "odin", "huginn", "muninn"})

	// The user of one is refused on the keys of the other, also when ODIN_NAME is wrong.
	_, err = cache.Open(north.cacheURL, two)
	require.Error(t, err)

	// Settings and the products that are on.
	require.Empty(t, north.embedding().Set(), "without Huginn there is no name to call")
	require.Equal(t, "emb-"+two.String(), south.embedding().Set())

	// The lock of the same space, and its script.
	held, err := north.lock.Take(ctx, user)
	require.NoError(t, err)
	other, err := south.lock.Take(ctx, user)
	require.NoError(t, err, "held up by the other installation")
	other.Release()
	require.True(t, held.Still(), "given back by the other installation")
	held.Release()
	require.False(t, held.Still())

	// Commits, with the number of the newest one.
	write := func(s *side, path string) {
		t.Helper()
		_, _, err := s.space.Commit(ctx, "user", []space.Change{{Op: domain.OpPut, Path: path, Body: strings.NewReader("x"), Size: 1}})
		require.NoError(t, err)
	}
	write(north, "a.txt")
	write(north, "b.txt")
	_, found := south.space.Hint(ctx)
	require.False(t, found, "the commits of the other installation are seen")
	write(south, "c.txt")
	for s, want := range map[*side]uint64{north: 2, south: 1} {
		n, found := s.space.Hint(ctx)
		require.True(t, found)
		require.Equal(t, want, n)
	}

	// What Heimdall publishes.
	group := ids.New("grp")
	setEntry(t, north.cache, cache.Key("heimdall", "groups"), map[string]any{"v": 1, "groups": []string{group}})
	groups, known, err := who.PublishedGroups{Cache: north.cache}.Existing(ctx)
	require.NoError(t, err)
	require.True(t, known)
	require.True(t, groups[group])
	_, known, err = who.PublishedGroups{Cache: south.cache}.Existing(ctx)
	require.NoError(t, err)
	require.False(t, known)

	// An alert that was told in one is still told in the other.
	raise := func(s *side) bool {
		return s.alerts.Raise(ctx, "muninn.test", "warning", alert.Daily, nil)
	}
	require.True(t, raise(north))
	require.False(t, raise(north))
	require.True(t, raise(south))

	// The consumers have the same names in both. The worker of each hears of its own spaces only: it has heard the later
	// event of its own installation, and the earlier one of the other has not come.
	spaces := map[*side]string{north: ids.New("spc"), south: ids.New("spc")}
	for _, s := range []*side{north, south} {
		_, err := index.CacheTime(s.cache)(ctx)
		require.NoError(t, err)
		w := &index.Worker{Tenant: tenant, Cache: s.cache, Clock: clock.System{}}
		go s.events(ctx, "muninn-index-deleted", "odin.muninn.space.deleted", w.Deleted)
		require.NoError(t, s.queue.Publish(ctx, "odin.muninn.space.deleted", queue.Actor{Kind: "internal", ID: "muninn"}, map[string]any{"space": spaces[s]}))
	}
	for s, own := range spaces {
		require.Eventually(t, func() bool {
			got, err := s.cache.SMembers(ctx, cache.Key(product, "index", "deleted"))
			return err == nil && len(got) > 0
		}, 30*time.Second, 20*time.Millisecond)
		got, err := s.cache.SMembers(ctx, cache.Key(product, "index", "deleted"))
		require.NoError(t, err)
		require.Equal(t, []string{own}, got)
	}
	// Read message by message, so that nothing hangs on when it came.
	for s, commits := range map[*side]int{north: 2, south: 1} {
		stream, err := s.js.Stream(ctx, events)
		require.NoError(t, err)
		info, err := stream.Info(ctx)
		require.NoError(t, err)
		count := map[string]int{}
		for n := info.State.FirstSeq; n <= info.State.LastSeq; n++ {
			m, err := stream.GetMsg(ctx, n)
			require.NoError(t, err)
			count[m.Subject]++
			if m.Subject == "odin.muninn.space.deleted" {
				require.Contains(t, string(m.Data), spaces[s])
			}
		}
		require.Equal(t, commits, count["odin.muninn.space.changed"])
		require.Equal(t, 1, count["odin.muninn.space.deleted"])
		require.Equal(t, 1, count[alert.Raised])
	}

	require.Equal(t, before, under(t, all, product+":"), "a key stands outside the two installations")
	for _, s := range []*side{north, south} {
		require.NotEmpty(t, under(t, all, s.name.CachePrefix()+product+":"))
	}
}

// emptied removes every object of a store of the test.
func emptied(t *testing.T, objects *blob.Store) {
	t.Helper()
	for {
		page, err := objects.List(context.Background(), "", "")
		if !assert.NoError(t, err) || len(page) == 0 {
			return
		}
		for _, o := range page {
			if !assert.NoError(t, objects.Delete(context.Background(), o.Key)) {
				return
			}
		}
	}
}
