// Package app starts every service of Muninn.
package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	root "github.com/iRavenIO/muninn"
	// The product's error codes are registered at start.
	"github.com/iRavenIO/muninn/internal/data"
	_ "github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/rqstore"
	"github.com/iRavenIO/muninn/internal/s3"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/store"
	"github.com/iRavenIO/muninn/internal/template"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/install"
	"github.com/iRavenIO/odin/pkg/instance"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/migrate"
	"github.com/iRavenIO/odin/pkg/once"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/iRavenIO/odin/pkg/rq"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/settings"
	"github.com/iRavenIO/odin/pkg/version"
	"github.com/iRavenIO/vor/send"
	"github.com/iRavenIO/vor/tell"
)

const (
	product = "muninn"
	// Migrate is the command that brings the tables up to date.
	Migrate = "migrate"

	checkEvery = 5 * time.Second
	drainFor   = 5 * time.Second
	finishIn   = 25 * time.Second
)

// Services are the run modes of the program.
var Services = []string{"store", "data", "index", "s3"}

// ErrRefused says that the installed release does not let this one start.
var ErrRefused = errors.New("the installed release refuses this one")

// The tenant names what the installation owns in the shared stores.
var tenantForm = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// boot holds the boot settings: what the program needs before it can read any other.
type boot struct {
	name                                       instance.Name
	baseURL, tenant, dbURL, cacheURL, queueURL string
	keyURL, keyRole, keyTokenFile              string
	workDir                                    string
	httpAddr, internalAddr                     string
	// Where Vör is, the folder in which the records for it wait, and the file with the key that sends them.
	vorURL, vorDir, vorTokenFile string
	proxies                      int
	debug                        bool
}

func readBoot(get func(string) string, command string) (boot, error) {
	b := boot{
		keyTokenFile: get("ODIN_KEYSERVICE_TOKEN_FILE"),
		vorURL:       get("ODIN_VOR_URL"),
		vorDir:       cmp.Or(get("ODIN_VOR_DIR"), "/var/lib/odin/vor"),
		vorTokenFile: cmp.Or(get("ODIN_VOR_TOKEN_FILE"), "/var/run/odin/vor.token"),
		httpAddr:     ":8080",
		internalAddr: ":8081",
		proxies:      1,
		debug:        get("ODIN_LOG_LEVEL") == "debug",
	}
	var name string
	needed := map[string]*string{
		"ODIN_NAME":     &name,
		"ODIN_BASE_URL": &b.baseURL, "ODIN_TENANT_ID": &b.tenant, "ODIN_MUNINN_DB_URL": &b.dbURL,
		"ODIN_CACHE_URL": &b.cacheURL, "ODIN_QUEUE_URL": &b.queueURL, "ODIN_KEYSERVICE_URL": &b.keyURL,
	}
	if b.keyTokenFile == "" {
		needed["ODIN_KEYSERVICE_ROLE"] = &b.keyRole
	}
	// Only a service decrypts anything.
	if command != Migrate {
		needed["MUNINN_WORK_DIR"] = &b.workDir
	}
	var missing []string
	for setting, to := range needed {
		if *to = get(setting); *to == "" {
			missing = append(missing, setting)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return b, fmt.Errorf("missing boot settings: %s", strings.Join(missing, ", "))
	}
	var err error
	if b.name, err = instance.Parse(name); err != nil {
		return b, err
	}
	if !tenantForm.MatchString(b.tenant) {
		return b, errors.New("ODIN_TENANT_ID is not an id")
	}
	if v := get("ODIN_HTTP_ADDR"); v != "" {
		b.httpAddr = v
	}
	if v := get("ODIN_INTERNAL_ADDR"); v != "" {
		b.internalAddr = v
	}
	if v := get("ODIN_TRUSTED_PROXIES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return b, errors.New("ODIN_TRUSTED_PROXIES is not a count")
		}
		b.proxies = n
	}
	return b, nil
}

type program struct {
	stop <-chan struct{} // closed when the service is told to stop
	boot
	service  string
	db       *rq.DB
	cache    cache.Client
	queue    *queue.Conn
	listener *listener
	sealer   *sealer.Sealer
	// limit is the memory of the container, 0 for none.
	limit int64
	// turn is that of the memory of `index` in a container; nil elsewhere.
	turn     turn
	install  *install.Reader
	teller   *tell.Teller
	files    fs.FS
	settings *settings.Set
	// keys are the space keys the service holds; nil for a service that opens no space.
	keys *seal.Keys
	// requests keeps the Idempotency-Keys; nil for a service that keeps none in the tables.
	requests *once.Keeper
	spaces   *space.Spaces
	gates    *who.Gate
	door     *s3.Handlers // of the service `s3`
	// catchUp is the service index's pass over the spaces that are behind their template.
	catchUp func(context.Context) error
	life    context.Context // of the work that goes on without a request
	whole   atomic.Bool     // rqlite has had a leader and the migrations
	huginn  atomic.Bool     // the installation has a Huginn
}

// open makes the connections. The caller closes the program also when open fails.
func (p *program) open() (err error) {
	if p.db, err = rq.Open(p.dbURL); err != nil {
		return err
	}
	if p.cache, err = cache.Open(p.cacheURL, p.name); err != nil {
		return err
	}
	// The user in the address chooses the installation's account.
	if p.queue, err = queue.Open(p.queueURL, p.tenant); err != nil {
		return err
	}
	if p.listener, err = openListener(p.queueURL, p.tenant, p.queue); err != nil {
		return err
	}
	if p.keyTokenFile != "" {
		p.sealer, err = sealer.OpenWithTokenFile(p.keyURL, p.keyTokenFile, p.name)
	} else {
		p.sealer, err = sealer.Open(p.keyURL, p.keyRole, p.name)
	}
	if err != nil {
		return err
	}
	p.settings = root.Settings().OpenWith(p.sealer)
	p.install = install.NewReader(p.cache, clock.System{})
	p.files = root.Migrations
	p.teller, err = tell.New(tell.Options{Service: product, Dir: p.vorDir, Address: cmp.Or(p.vorURL, p.baseURL), Audience: p.baseURL,
		Credential: send.TokenFile(p.vorTokenFile), Install: p.install, Most: func() int64 { return p.settings.Int("muninn.ledger.waiting") }})
	return err
}

func (p *program) close() {
	if p.teller != nil {
		_ = p.teller.Close()
	}
	if p.listener != nil {
		p.listener.nc.Close()
	}
	if p.queue != nil {
		p.queue.Close()
	}
	if p.cache != nil {
		_ = p.cache.Close()
	}
}

// Run does what the first argument of the program names: a service until ctx ends, or `migrate`.
func Run(ctx context.Context, command string) error {
	b, err := readBoot(os.Getenv, command)
	if err != nil {
		return err
	}
	logx.Setup(os.Stdout, logx.Word(command), b.debug)
	// First of all: what an earlier run decrypted goes, also when no store answers.
	if command != Migrate {
		if err := emptyWorkDir(b.workDir); err != nil {
			return err
		}
	}
	p := &program{boot: b, service: command}
	defer p.close()
	if err := p.open(); err != nil {
		return err
	}
	state, err := p.install.State(ctx)
	if err != nil {
		return err
	}
	if err := version.CheckStart(state.Version, state.UpgradingTo); err != nil {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}
	if command == Migrate {
		return p.migrate(ctx)
	}
	p.bound(os.DirFS("/"), os.Getenv("GOMEMLIMIT"))
	return p.serve(ctx)
}

func (p *program) migrate(ctx context.Context) error {
	applied, err := migrate.RQLite(ctx, p.db, product, p.files)
	if err != nil {
		return err
	}
	logx.Event(ctx, "migrate.rqlite", logx.Count(len(applied)))
	return p.queue.EnsureStreams(ctx, product)
}

// ownWait is how long rqlite's own node may take to answer when there is no leader.
const ownWait = 2 * time.Second

// tablesReady tells whether the migrations are applied and rqlite has a leader. Once a service has had both, it needs only
// that its node still reads: the spaces that are there work without a leader, and were every
// copy unready at once no request would be sent to any.
func (p *program) tablesReady(ctx context.Context) bool {
	behind, err := migrate.Behind(ctx, p.db, product, p.files)
	if err == nil && !behind && p.db.Ping(ctx) == nil {
		p.whole.Store(true)
		return true
	}
	if !p.whole.Load() || err == nil && behind {
		return false
	}
	// The limit of the check may be spent on the leader that is not there.
	own, stop := context.WithTimeout(context.WithoutCancel(ctx), ownWait)
	defer stop()
	_, err = p.db.Query(own, rq.None, rq.Stmt{SQL: "SELECT 1"})
	return err == nil
}

func (p *program) ready(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, checkEvery)
	defer cancel()
	// The tables last: without a leader they can take all the time there is.
	return p.settings.Ready() && p.cache.Ping(ctx) == nil && p.queue.Ping(ctx) == nil && p.tablesReady(ctx)
}

// router registers the routes of the service. `index` has none.
func (p *program) router() *authz.Router {
	verifier := credential.NewVerifier(credential.Config{BaseURL: p.baseURL, Tenant: p.tenant}, p.cache, clock.System{})
	limits := httpx.Limits{Product: product, Cache: p.cache, Clock: clock.System{}, Proxies: p.proxies}
	if p.service == "store" {
		// The routes of data keep their keys in the space itself, and need no leader of rqlite.
		var err error
		if p.requests, err = rqstore.New(p.db, p.tenant).Keys(clock.System{}); err != nil {
			panic(err) // the prefix of the table is written in the code
		}
		limits.Keys = p.requests
	}
	rt := authz.NewRouter(authz.Deps{
		Limits:       limits,
		BaseURL:      p.baseURL,
		InstallState: p.install.Phase,
		Verifier:     verifier,
	})
	switch p.service {
	case "store":
		gate, keys := p.gate(verifier)
		p.keys, p.spaces, p.gates = keys, gate.Spaces, gate
		(&store.Handlers{Gate: gate, Stop: p.stop, EmbeddingName: p.embeddingName}).Routes(rt)
	case "data":
		gate, keys := p.gate(verifier)
		p.keys, p.spaces, p.gates = keys, gate.Spaces, gate
		ms := func(name string) func() time.Duration {
			return func() time.Duration { return time.Duration(p.settings.Int(name)) * time.Millisecond }
		}
		mb := func(name string) func() int64 { return func() int64 { return p.settings.Int(name) << 20 } }
		handlers := &data.Handlers{Gate: gate, QueryTime: ms("muninn.sql.query_ms"), ExecTime: ms("muninn.sql.exec_ms"),
			TableBytes: mb("muninn.table.max_mb"), MemoryBytes: p.statementMemory, MemoryBound: p.room,
			MaxItems: func() int64 { return p.settings.Int("muninn.vectors.max_items") }, Embed: p.embedding()}
		if p.limit != 0 {
			tableMaker(gate).Room = handlers.Tables
		}
		handlers.Routes(rt)
	case "s3":
		gate, keys := p.gate(verifier)
		p.keys, p.spaces, p.gates = keys, gate.Spaces, gate
		p.door = &s3.Handlers{Gate: gate, Clock: clock.System{}}
		p.door.Routes(rt)
	case "index":
		gate, keys := p.gate(verifier)
		if p.limit != 0 {
			p.turn = make(turn, 1)
			tableMaker(gate).Room = p.turn.room(p.indexMemory, tableWait)
		}
		p.keys, p.spaces, p.catchUp = keys, gate.Spaces, gate.CatchUp
	}
	return rt
}

// tableMaker is what makes the tables of templates for the gate.
func tableMaker(g *who.Gate) *template.Maker { return g.Files.(*template.Maker) }

// health adds the two health routes to the internal port.
func health(next http.Handler, ready func() bool) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", next)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// serve answers on both ports until ctx ends, then drains.
func (p *program) serve(ctx context.Context) error {
	// Background work outlives ctx: it is stopped only after the running requests have ended.
	background, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	var work sync.WaitGroup
	p.life = background
	defer func() {
		stopBackground()
		work.Wait()
		if p.gates != nil {
			p.gates.Wait()
		}
	}()
	p.lookForHuginn(ctx)
	// Also declares the settings to Odin.
	if err := p.settings.Start(background, p.cache, p.queue); err != nil {
		return err
	}
	p.sayMemory(ctx)
	id := ids.New("cpy")
	var ready, stopping atomic.Bool
	work.Go(func() {
		// An upgrade counts this copy only while it is ready.
		version.Report(background, p.cache, product, p.service, id, func() bool { return ready.Load() && !stopping.Load() })
	})

	check := func() {
		p.lookForHuginn(ctx)
		now := p.ready(ctx)
		if !ready.Swap(now) && now {
			logx.Event(ctx, "service.ready")
		}
	}
	p.stop = ctx.Done()
	rt := p.router()
	if p.keys != nil {
		// Also overwrites every held key at the end.
		work.Go(func() { p.keys.Run(background) })
	}
	if p.requests != nil {
		work.Go(func() { p.requests.Run(background) })
	}
	metrics := &httpx.Metrics{}
	if p.gates != nil {
		metrics.Gauge("muninn_template_failed_total", func() float64 { return float64(p.gates.TemplateFailures()) })
	}
	if p.service == "data" {
		memoryGauges(metrics)
	}
	if p.service == "store" {
		// Only this service tells the ledger of something, and needs a folder for it.
		work.Go(func() { p.teller.Run(background) })
		work.Go(func() {
			p.events(background, "muninn-store-groups", "odin.heimdall.group.deleted", p.gates.GroupDeleted)
		})
		work.Go(func() { p.events(background, "muninn-store-users", "odin.heimdall.user.deleted", p.gates.UserDeleted) })
		work.Go(func() { p.sweepShared(background) })
		metrics.Gauge("muninn_deleted_users_waiting", func() float64 { n, _ := p.gates.Deleting(); return float64(n) })
		metrics.Gauge("muninn_deleted_users_oldest_seconds", func() float64 { _, age := p.gates.Deleting(); return age.Seconds() })
	}
	if p.service == "index" {
		// It answers nobody, so it stops at once when it is told to: what it leaves is ended by the next one.
		w := p.worker()
		work.Go(func() { p.events(ctx, "muninn-index-changed", "odin.muninn.space.changed", w.Changed) })
		work.Go(func() { p.events(ctx, "muninn-index-deleted", "odin.muninn.space.deleted", w.Deleted) })
		work.Go(func() { w.Run(ctx) })
		work.Go(func() { p.catchingUp(ctx) })
		metrics.Split("muninn_index_total", "what", w.Counts)
		metrics.Gauge("muninn_index_waiting", w.Waiting)
		metrics.Gauge("muninn_index_damaged_spaces", w.Damaged)
		metrics.Split("muninn_index_clock_ahead_seconds", "clock", w.Clocks)
	}
	internal := http.NewServeMux()
	internal.Handle("/", metrics.Count(rt.Internal()))
	internal.Handle("GET /metrics", metrics)
	failed := make(chan error, 2)
	var servers []*http.Server
	defer func() {
		for _, s := range servers {
			_ = s.Close()
		}
	}()
	listen := func(address string, h http.Handler) error {
		l, err := net.Listen("tcp", address)
		if err != nil {
			return err
		}
		s := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
		servers = append(servers, s)
		work.Go(func() {
			if err := s.Serve(l); !errors.Is(err, http.ErrServerClosed) {
				failed <- err
			}
		})
		return nil
	}
	public := rt.Public()
	if p.door != nil {
		public = p.door.Front(public)
	}
	if err := listen(p.httpAddr, metrics.Count(public)); err != nil {
		return err
	}
	if err := listen(p.internalAddr, health(internal, func() bool { return ready.Load() && !stopping.Load() })); err != nil {
		return err
	}

	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for check(); ctx.Err() == nil; {
		select {
		case <-tick.C:
			check()
			if p.spaces != nil {
				p.spaces.Sweep()
			}
		case err := <-failed:
			return err
		case <-ctx.Done():
		}
	}

	stopping.Store(true)
	<-time.After(drainFor) // the entry stops sending requests here once /readyz fails
	end, cancel := context.WithTimeout(background, finishIn)
	defer cancel()
	ended := make([]error, len(servers))
	var closing sync.WaitGroup
	for i, s := range servers {
		closing.Go(func() { ended[i] = s.Shutdown(end) })
	}
	closing.Wait()
	return errors.Join(ended...)
}
