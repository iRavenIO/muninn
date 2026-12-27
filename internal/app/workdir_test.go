package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The program is started as a service with stores that do not answer: the work folder is emptied before any of
// them is asked. A link in it is removed and what it points at stays.
func TestWorkDir_EmptiedAtStart(t *testing.T) {
	for _, service := range Services {
		t.Run(service, func(t *testing.T) {
			dir, outside := t.TempDir(), t.TempDir()
			kept := filepath.Join(outside, "kept")
			require.NoError(t, os.WriteFile(kept, []byte("x"), 0o600))
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "segments", "deep"), 0o700))
			for _, name := range []string{"table.db", ".hidden", "segments/deep/1"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600))
			}
			require.NoError(t, os.Symlink(outside, filepath.Join(dir, "folder-link")))
			require.NoError(t, os.Symlink(kept, filepath.Join(dir, "file-link")))
			for name, value := range map[string]string{
				"ODIN_NAME": "north", "ODIN_BASE_URL": "https://muninn.test", "ODIN_TENANT_ID": "tnt_test", "ODIN_MUNINN_DB_URL": "http://127.0.0.1:1",
				"ODIN_CACHE_URL": "redis://127.0.0.1:1", "ODIN_QUEUE_URL": "nats://127.0.0.1:1",
				"ODIN_KEYSERVICE_URL": "http://127.0.0.1:1", "ODIN_KEYSERVICE_ROLE": "odin-muninn", "MUNINN_WORK_DIR": dir,
			} {
				t.Setenv(name, value)
			}
			require.Error(t, Run(t.Context(), service))

			left, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, left)
			require.FileExists(t, kept)
		})
	}
}

func TestWorkDir_DangerousValuesAreRefused(t *testing.T) {
	// Only the check is called: a fault in it must not empty anything.
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "kept"), []byte("x"), 0o600))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink("/", link))
	for _, dir := range []string{"", "work", ".", "/", "//", link, home, home + "/", filepath.Join(home, "absent"), filepath.Join(home, "kept")} {
		_, err := checkWorkDir(dir)
		require.Error(t, err, dir)
	}
	_, err := checkWorkDir(t.TempDir())
	require.NoError(t, err)
}

func TestBoot_ServicesNeedTheWorkFolder(t *testing.T) {
	env := map[string]string{
		"ODIN_NAME": "north", "ODIN_BASE_URL": "https://muninn.test", "ODIN_TENANT_ID": "tnt_test", "ODIN_MUNINN_DB_URL": "x",
		"ODIN_CACHE_URL": "x", "ODIN_QUEUE_URL": "x", "ODIN_KEYSERVICE_URL": "x", "ODIN_KEYSERVICE_ROLE": "x",
	}
	get := func(name string) string { return env[name] }
	for _, service := range Services {
		_, err := readBoot(get, service)
		require.ErrorContains(t, err, "MUNINN_WORK_DIR")
	}
	_, err := readBoot(get, Migrate)
	require.NoError(t, err)
}
