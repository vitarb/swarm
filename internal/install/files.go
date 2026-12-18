package install

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// readOptional returns a file's bytes, or exists=false if it is not there.
func readOptional(path string) (data []byte, exists bool, err error) {
	data, err = os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

// writeAtomic replaces path with data through a temp file and a rename, so a
// harness never reads half a config. An existing file keeps its mode.
func writeAtomic(path string, data []byte, mode fs.FileMode) error {
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op after the rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// writeOrRemove writes data, or removes the file when data is nil.
func writeOrRemove(path string, data []byte, mode fs.FileMode) error {
	if data == nil {
		return os.Remove(path)
	}
	return writeAtomic(path, data, mode)
}
