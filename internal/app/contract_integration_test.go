//go:build integration

package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The commits whose contracts the service has to keep.
const (
	skeinDrivers = "1a501d11ca54b6e90f198b5707fa15c1e60f7477"
	skeinOdin    = "9ff6bc7ac3d27765b1a4b12efee1a16b81c85963"
)

// The contracts of Skein for SQL and for vectors, through the drivers for this service. It needs uv and the network.
func TestTheContractsOfSkein(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv is not there")
	}
	s, _, _ := dataSetup(t)
	logs := start(t, s, "data")
	credential := filepath.Join(t.TempDir(), "credential")
	require.NoError(t, os.WriteFile(credential, []byte(s.token(t)), 0o600))
	args := []string{"run", "--no-project", "--no-sources", "--python", "3.13", "--with", "pytest", "--with", "skein-core==0.11.3",
		"--with", "skein-drivers-odin @ git+https://github.com/iRavenIO/skein-odin@" + skeinOdin + "#subdirectory=packages/odin"}
	for _, name := range []string{"agent", "sql", "vectors"} {
		args = append(args, "--with", "skein-drivers-"+name+" @ git+https://github.com/iRavenIO/skein-drivers@"+skeinDrivers+"#subdirectory=packages/"+name)
	}
	cmd := exec.CommandContext(t.Context(), "uv", append(args, "python", "-m", "pytest", "-q", "-p", "no:cacheprovider",
		"--rootdir", "../../test/contract", "../../test/contract/test_service.py")...)
	cmd.Env = append(os.Environ(), "MUNINN_ADDRESS=http://"+envOf(s.env, "ODIN_HTTP_ADDR"), "MUNINN_CREDENTIAL="+credential)
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	require.NoError(t, err, "%s", logs)
}
