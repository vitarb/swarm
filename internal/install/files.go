package install

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// profileInfo protects user-managed dotfiles. Replacing a symlink would
// unlink it, while a linked directory would redirect writes elsewhere.
func profileInfo(path string) (fs.FileInfo, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, fmt.Errorf("expected an absolute profile path, got %q", path)
	}
	var file fs.FileInfo
	for p := path; p != filepath.Dir(p); p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to edit profile through symbolic link %s", p)
		}
		if p == path {
			if !info.Mode().IsRegular() || info.Mode().Perm()&0200 == 0 {
				return nil, fmt.Errorf("%s is not a writable regular file", p)
			}
			file = info
		}
	}
	return file, nil
}

// ReadProfile reads an editable profile, returning exists=false for a missing file.
func ReadProfile(path string) (data []byte, exists bool, err error) {
	info, err := profileInfo(path)
	if err != nil || info == nil {
		return nil, false, err
	}
	data, err = os.ReadFile(path)
	return data, err == nil, err
}

// WriteProfile replaces a profile atomically, preserving an existing file's mode.
func WriteProfile(path string, data []byte, mode fs.FileMode) error {
	info, err := profileInfo(path)
	if err != nil {
		return err
	}
	if info != nil {
		mode = info.Mode().Perm()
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
	return WriteProfile(path, data, mode)
}
