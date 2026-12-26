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
// the file's place with the file's permissions. A file that can't be
// opened for writing, such as a read-only baseline, isn't replaced: the
// error is returned. If the folder doesn't allow a new file there, the
// file is written in place instead, and if the temporary file can't take
// its place, as when the file is itself a mount point, its content is
// copied in place: losing the guarantee is better than losing the write.
// Replacing a file breaks any hard link to it. A symbolic link is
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

// rename is os.Rename, replaceable in tests.
var rename = os.Rename

// replace writes a temporary file next to path and renames it over path.
func replace(path string, perm fs.FileMode, write func(io.Writer) error) error {
	// A file that can't be written stays as it is, as it would if written
	// in place; replacing it would get round its permissions.
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		// For example, a writable file in a folder that isn't.
		return writeTo(path, write, false)
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // gone already once renamed
	if err := errors.Join(write(tmp), tmp.Close()); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		return err
	}
	if rename(tmp.Name(), path) == nil {
		return nil
	}
	// For example, a file mounted on its own can't be replaced, only
	// written: copy the finished content in place.
	return writeTo(path, func(w io.Writer) error {
		done, err := os.Open(tmp.Name())
		if err != nil {
			return err
		}
		defer done.Close()
		_, err = io.Copy(w, done)
		return err
	}, false)
}
