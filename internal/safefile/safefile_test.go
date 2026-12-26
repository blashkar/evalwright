package safefile

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeString(s string) func(io.Writer) error {
	return func(w io.Writer) error {
		_, err := io.WriteString(w, s)
		return err
	}
}

// failAfter writes s and then fails, as a write that runs out of disk would.
func failAfter(s string) func(io.Writer) error {
	return func(w io.Writer) error {
		if _, err := io.WriteString(w, s); err != nil {
			return err
		}
		return errors.New("disk full")
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, de := range des {
		names = append(names, de.Name())
	}
	return names
}

// A write that fails part-way leaves an existing file as it was, and no
// temporary file.
func TestFailedWriteKeepsTheOldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "base.json")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, failAfter("new, cut off")); err == nil {
		t.Fatal("Write succeeded")
	}
	if got := read(t, path); got != "old" {
		t.Errorf("file = %q, want the old content", got)
	}
	if got := entries(t, dir); len(got) != 1 {
		t.Errorf("folder holds %v, want only the file", got)
	}
}

// A write that fails part-way leaves no new file behind.
func TestFailedWriteLeavesNoNewFile(t *testing.T) {
	dir := t.TempDir()
	if err := Write(filepath.Join(dir, "new.json"), failAfter("cut off")); err == nil {
		t.Fatal("Write succeeded")
	}
	if got := entries(t, dir); len(got) != 0 {
		t.Errorf("folder holds %v, want nothing", got)
	}
}

// A replaced file keeps its permissions.
func TestReplaceKeepsPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permissions to keep")
	}
	path := filepath.Join(t.TempDir(), "results.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, writeString("new")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != "new" || fi.Mode().Perm() != 0o600 {
		t.Errorf("file = %q with mode %v, want new content with 0600", got, fi.Mode().Perm())
	}
}

// Writing through a symbolic link replaces the file it points to and keeps
// the link.
func TestWriteThroughLink(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "target.json"), filepath.Join(dir, "link.json")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	if err := Write(link, writeString("new")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 || read(t, target) != "new" {
		t.Errorf("link mode %v, target %q; want the link kept and the target replaced", fi.Mode(), read(t, target))
	}
}

// A file that isn't a regular file, such as the null device, is written
// to directly, not replaced.
func TestWriteToDevice(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the null device can't be examined like a file on Windows")
	}
	if err := Write(os.DevNull, writeString("discarded")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(os.DevNull)
	if err != nil || fi.Mode()&os.ModeDevice == 0 {
		t.Errorf("%s is now %v, %v; want it still a device", os.DevNull, fi, err)
	}
}

// A writable file in a folder that doesn't allow new files is still
// replaced, written in place.
func TestReplaceInReadOnlyFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only folder still allows new files on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can create files in a read-only folder")
	}
	dir := filepath.Join(t.TempDir(), "read-only")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "r.json")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := Write(path, writeString("new")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := read(t, path); got != "new" {
		t.Errorf("file = %q, want the new content", got)
	}
}

// A file that can't be written isn't replaced either: the write fails and
// the file stays as it was.
func TestReadOnlyFileIsNotReplaced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only file can't be cleaned up after the test on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only file")
	}
	path := filepath.Join(t.TempDir(), "base.json")
	if err := os.WriteFile(path, []byte("old"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, writeString("new")); err == nil {
		t.Error("Write succeeded, want it refused")
	}
	if got := read(t, path); got != "old" {
		t.Errorf("file = %q, want it untouched", got)
	}
}

// When the temporary file can't take the file's place, as for a file
// mounted on its own, the new content is copied in place.
func TestRenameFailureCopiesInPlace(t *testing.T) {
	rename = func(string, string) error { return errors.New("device or resource busy") }
	t.Cleanup(func() { rename = os.Rename })
	dir := t.TempDir()
	path := filepath.Join(dir, "r.json")
	if err := os.WriteFile(path, []byte("old content, longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, writeString("new")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := read(t, path); got != "new" {
		t.Errorf("file = %q, want the new content", got)
	}
	if got := entries(t, dir); len(got) != 1 {
		t.Errorf("folder holds %v, want only the file", got)
	}
}
