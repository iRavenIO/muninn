package app

import (
	"errors"
	"os"
	"path/filepath"
)

// checkWorkDir returns the folder that dir names, links followed, if it may be emptied. A wrong value must not
// empty the whole disk or a person's files.
func checkWorkDir(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", errors.New("MUNINN_WORK_DIR is not an absolute path")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", errors.New("MUNINN_WORK_DIR is not a folder that is there")
	}
	if info, err := os.Stat(real); err != nil || !info.IsDir() {
		return "", errors.New("MUNINN_WORK_DIR is not a folder")
	}
	if real == filepath.Dir(real) {
		return "", errors.New("MUNINN_WORK_DIR may not be the root of the disk")
	}
	if home, err := os.UserHomeDir(); err == nil {
		if h, err := filepath.EvalSymlinks(home); err == nil && h == real {
			return "", errors.New("MUNINN_WORK_DIR may not be the home folder")
		}
	}
	return real, nil
}

// emptyWorkDir removes what an earlier run left in the work folder: decrypted table files and segments. The
// folder itself stays, since it is a mounted volume. A folder that cannot be emptied stops the start. No error
// holds a name from inside the folder.
func emptyWorkDir(dir string) error {
	real, err := checkWorkDir(dir)
	if err != nil {
		return err
	}
	// Nothing outside the folder is reached: a link in it is removed, never followed.
	root, err := os.OpenRoot(real)
	if err != nil {
		return errors.New("MUNINN_WORK_DIR cannot be opened")
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(".")
	if err != nil {
		return errors.New("MUNINN_WORK_DIR cannot be read")
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return errors.New("MUNINN_WORK_DIR cannot be read")
	}
	for _, name := range names {
		if err := root.RemoveAll(name); err != nil {
			return errors.New("MUNINN_WORK_DIR cannot be emptied")
		}
	}
	return nil
}
