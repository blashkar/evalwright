// Package safefile writes files so that a write that fails part-way leaves
// no cut-off file behind, and an existing file as it was.
package safefile

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Write creates or replaces the file at path with what write writes.
//
// An existing regular file is replaced only once the new content is fully
// written: it goes to a temporary file in the same folder, which then takes
// the file's place with the file's permissions. A symbolic link is
// followed, so the file it points to is replaced, not the link. A new file
// is written where it is, and removed if the write fails. Anything else,
// such as /dev/null, is written to directly.
func Write(path string, write func(io.Writer) error) error {
	target := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		target = resolved
	}
	fi, err := os.Stat(target)
	switch {
	case err == nil && fi.Mode().IsRegular():
		return replace(target, fi.Mode().Perm(), write)
	case err == nil:
		return writeTo(target, write, false)
	case errors.Is(err, fs.ErrNotExist):
		return writeTo(target, write, true)
	default:
		return err
	}
}

// writeTo writes to the file at path, creating it if needed, and removes it
// after a failed write if remove is set.
func writeTo(path string, write func(io.Writer) error, remove bool) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	// Close can report a failed write (e.g. disk full), so its error counts.
	err = errors.Join(write(f), f.Close())
	if err != nil && remove {
		_ = os.Remove(path)
	}
	return err
}

// replace writes a temporary file next to path and renames it over path.
func replace(path string, perm fs.FileMode, write func(io.Writer) error) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	if err := errors.Join(write(tmp), tmp.Close()); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
