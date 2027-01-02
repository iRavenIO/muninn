package app

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/install"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

func TestInstallation_StopsWithoutARightName(t *testing.T) {
	env := map[string]string{
		"ODIN_BASE_URL": "https://muninn.test", "ODIN_TENANT_ID": "tnt_test", "ODIN_MUNINN_DB_URL": "x",
		"ODIN_CACHE_URL": "x", "ODIN_QUEUE_URL": "x", "ODIN_KEYSERVICE_URL": "x", "ODIN_KEYSERVICE_ROLE": "x", "MUNINN_WORK_DIR": "x",
	}
	get := func(name string) string { return env[name] }
	for _, command := range append([]string{Migrate}, Services...) {
		env["ODIN_NAME"] = ""
		_, err := readBoot(get, command)
		require.EqualError(t, err, "missing boot settings: ODIN_NAME")
		for _, wrong := range []string{"North", "a:b", "default"} {
			env["ODIN_NAME"] = wrong
			_, err = readBoot(get, command)
			require.ErrorContains(t, err, "ODIN_NAME", wrong)
		}
		env["ODIN_NAME"] = "north"
		b, err := readBoot(get, command)
		require.NoError(t, err)
		require.Equal(t, "north", b.name.String())
	}
}

// ofProgram gives every file of the program with this ending.
func ofProgram(t *testing.T, ending string, each func(path, text string)) {
	t.Helper()
	require.NoError(t, filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ending) || strings.HasSuffix(path, "_test.go") {
			return err
		}
		b, err := os.ReadFile(path)
		if err == nil {
			each(path, string(b))
		}
		return err
	}))
}

// Another place that opens a store would reach the keys of every installation.
func TestInstallation_OnePlaceOpensTheStores(t *testing.T) {
	// A field with the name sealer opens a value, not the store.
	opens := regexp.MustCompile(`(?m)(?:^|[^.\w])(cache\.Open|queue\.Open|sealer\.Open\w*|redis\.New\w*|nats\.Connect)\(|\.EnsureStreams\(|go-redis`)
	seen := 0
	// Called by open alone.
	listens := filepath.Join("..", "..", "internal", "app", "consume.go")
	ofProgram(t, ".go", func(path, text string) {
		found := opens.FindAllString(text, -1)
		if path == filepath.Join("..", "..", "internal", "app", "app.go") {
			seen = len(found)
			return
		}
		if path == listens {
			require.Len(t, found, 1, path)
			return
		}
		require.Empty(t, found, path)
	})
	require.Equal(t, 5, seen, "the cache, the queue, its streams, and the key service in two ways")
}

// The user of an installation may send only some commands, and the prefix is put before what is in KEYS alone.
func TestInstallation_ScriptsStayInTheirPart(t *testing.T) {
	called := regexp.MustCompile(`redis\.p?call\('([A-Z]+)'(?:, *([^,)]+))?`)
	seen := 0
	ofProgram(t, ".lua", func(path, text string) {
		found := called.FindAllStringSubmatch(text, -1)
		require.Len(t, found, strings.Count(text, "redis."), path)
		for _, m := range found {
			seen++
			require.True(t, slices.Contains(cache.Rights, "+"+strings.ToLower(m[1])), "%s calls %s", path, m[1])
			if m[2] != "" {
				require.Regexp(t, `^KEYS\[\d+\]$`, m[2], path)
			}
		}
	})
	require.Equal(t, 5, seen)
}

func TestInstallation_WithoutHuginnNoTextGoesOut(t *testing.T) {
	clk := testkit.Clock(time.Now())
	store := testkit.Cache(clk)
	say := func(products string) {
		require.NoError(t, store.Set(t.Context(), cache.Key("odin", "install"), `{"v":1,"state":"installing"`+products+`}`, 0))
	}
	// There are no settings here: to ask them for the name would end the test.
	p := &program{install: install.NewReader(store, clk)}
	_, err := p.embedding().Embed(t.Context(), embed.Query, []string{"x"})
	require.True(t, errs.Is(err, "embed_unavailable"), "before the first answer")
	say(`,"products":["heimdall","odin","muninn"]`)
	p.lookForHuginn(t.Context())
	require.Empty(t, p.embedding().Set())
	_, err = p.embedding().Embed(t.Context(), embed.Query, []string{"x"})
	require.True(t, errs.Is(err, "embed_unavailable"))

	say(`,"products":["heimdall","odin","huginn","muninn"]`)
	p.lookForHuginn(t.Context())
	require.True(t, p.huginn.Load())
	store.SetDown(true)
	p.lookForHuginn(t.Context())
	require.True(t, p.huginn.Load(), "the last answer stays")
	store.SetDown(false)
	say(`,"products":["heimdall","odin","muninn"]`)
	p.lookForHuginn(t.Context())
	require.False(t, p.huginn.Load(), "switched off")
	// An Odin that says nothing of products has them all.
	say("")
	p.lookForHuginn(t.Context())
	require.True(t, p.huginn.Load())
}
