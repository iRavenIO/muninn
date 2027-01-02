//go:build integration

package s3_test

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/odin/pkg/testkit"

	"github.com/iRavenIO/muninn/internal/s3/sign"
)

// The clients that people use, over the real object store, with nothing set but what the README names. MUNINN_S3_CLIENTS=all also runs
// those that a runner does not bring: rclone, and the JavaScript SDK from the folder in MUNINN_S3_NODE.
func TestClients(t *testing.T) {
	w := newWorldOn(t, realStore(t), time.Now())
	w.clients(t, w.env())
}

// The same clients with a pair that means nothing, behind a gateway that puts the credential over their signature.
func TestClients_BehindAGateway(t *testing.T) {
	w := newWorldOn(t, realStore(t), time.Now())
	to, err := url.Parse(w.base)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(to)
		r.Out.Header.Set("Authorization", "Bearer "+w.token)
	}}
	gateway := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		proxy.ServeHTTP(smallNames{rw}, r)
	}))
	t.Cleanup(gateway.Close)
	env := slices.DeleteFunc(w.env(), func(v string) bool { return strings.HasPrefix(v, "AWS_SESSION_TOKEN=") })
	w.clients(t, append(env, "ENDPOINT="+gateway.URL+"/muninn/s3", "AWS_SECRET_ACCESS_KEY=odin"))
}

// smallNames writes the names of metadata in small letters, as the door does. Go would begin them with capitals, and boto3 gives them
// as they come.
type smallNames struct{ http.ResponseWriter }

func (s smallNames) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s smallNames) WriteHeader(status int) {
	h := s.Header()
	for name, v := range h {
		if small := strings.ToLower(name); strings.HasPrefix(small, "x-amz-meta-") {
			delete(h, name)
			h[small] = v
		}
	}
	s.ResponseWriter.WriteHeader(status)
}

func (w *world) clients(t *testing.T, env []string) {
	t.Helper()
	runs := map[string][]string{
		"boto.py": {"uv", "run", "--no-project", "--with", "boto3==1.43.50", "python"},
		"cli.sh":  {"sh"},
	}
	if os.Getenv("MUNINN_S3_CLIENTS") == "all" {
		runs["rclone.sh"], runs["js.mjs"] = []string{"sh"}, []string{"node"}
	}
	for script, run := range runs {
		t.Run(script, func(t *testing.T) {
			file, err := filepath.Abs(filepath.Join("testdata", "clients", script))
			require.NoError(t, err)
			dir := t.TempDir()
			if script == "js.mjs" {
				b, err := os.ReadFile(file)
				require.NoError(t, err)
				file = filepath.Join(dir, script)
				require.NoError(t, os.WriteFile(file, b, 0o600))
				require.NoError(t, os.Symlink(filepath.Join(os.Getenv("MUNINN_S3_NODE"), "node_modules"), filepath.Join(dir, "node_modules")))
			}
			cmd := exec.CommandContext(t.Context(), run[0], append(run[1:], file)...)
			cmd.Dir = dir
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
		})
	}
}

// The commits whose store the door has to serve without a change of it.
const (
	skeinPlatform = "47a405ef46f3a2e0febc89e675e5aa85f8e97cf8"
	skeinDrivers  = "98cf4023877195bd3294919246da10686370be69"
)

func TestTheStoreOfSkein(t *testing.T) {
	w := newWorldOn(t, realStore(t), time.Now())
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--no-project", "--no-sources", "--python", "3.13", "--with", "pytest",
		"--with", "skein-core==0.11.3",
		"--with", "skein-stores-s3 @ git+https://github.com/iRavenIO/skein-platform@"+skeinPlatform+"#subdirectory=packages/stores-s3",
		"--with", "skein-drivers-s3 @ git+https://github.com/iRavenIO/skein-drivers@"+skeinDrivers+"#subdirectory=packages/s3",
		"--with", "skein-drivers-files @ git+https://github.com/iRavenIO/skein-drivers@"+skeinDrivers+"#subdirectory=packages/files",
		"python", "-m", "pytest", "-v", "--durations=5", "-p", "no:cacheprovider", "--rootdir", "../../test/contract", "../../test/contract/test_s3.py")
	cmd.Env = w.env()
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stdout
	require.NoError(t, cmd.Run())
}

// env has what a client needs to reach the door.
func (w *world) env() []string {
	return append(os.Environ(), "ENDPOINT="+w.base+"/muninn/s3", "AWS_ACCESS_KEY_ID=odin", "AWS_SECRET_ACCESS_KEY="+sign.Secret(w.token),
		"AWS_SESSION_TOKEN="+w.token, "AWS_REGION=odin", "AWS_DEFAULT_REGION=odin", "AWS_CONFIG_FILE=/dev/null",
		"AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_EC2_METADATA_DISABLED=true", "AWS_MAX_ATTEMPTS=1")
}

// The store itself must not keep a put whose end is wrong, and must let one of many win.
func TestDoor_RealStore(t *testing.T) {
	w := newWorldOn(t, realStore(t), time.Now())
	require.Equal(t, 200, w.do("PUT", "me/a", "", "before").status)
	require.Equal(t, 400, w.do("PUT", "me/a", "", "after", "X-Amz-Checksum-Crc32", "DUoRhQ==").status)
	require.Equal(t, "before", w.do("GET", "me/a", "", "").body)
	oneOfAHundred(t, w)
}

func realStore(t *testing.T) objectStore {
	t.Helper()
	return testkit.Stack(t).Blob("muninn")
}
