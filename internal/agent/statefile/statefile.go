// Package statefile writes the files with the agent's state so that a crash leaves the old content or
// the new one, never half of it.
//
// Root writes and reads some of them in a directory of the service's user. So no link in there is ever followed, and
// what root writes belongs to the directory's owner.
package statefile

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// TempSuffix ends the name of a file that is being written. One that is found at start is a leftover.
const TempSuffix = ".tmp"

// Write replaces the file at path with the parts, one after the other. Only its owner can read it.
// Two writers of one path must not run at the same time.
func Write(path string, parts ...[]byte) error {
	return write(path, true, parts...)
}

// WriteRuntime replaces an ephemeral file at path with the parts, one after the other, without syncing to disk.
// Only its owner can read it. Two writers of one path must not run at the same time.
func WriteRuntime(path string, parts ...[]byte) error {
	return write(path, false, parts...)
}

func write(path string, sync bool, parts ...[]byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return replace(path, 0o600, sync, func(f io.Writer) error {
		for _, p := range parts {
			if _, err := f.Write(p); err != nil {
				return err
			}
		}
		return nil
	})
}

// Replace writes the file at path anew, in a directory that is there.
func Replace(path string, mode fs.FileMode, content func(io.Writer) error) error {
	return replace(path, mode, true, content)
}

func replace(path string, mode fs.FileMode, sync bool, content func(io.Writer) error) (err error) {
	root := os.Geteuid() == 0
	dir, err := open(filepath.Dir(path), root)
	if err != nil {
		return err
	}
	defer dir.Close()
	name := filepath.Base(path)
	tmp := name + TempSuffix
	if err := dir.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			_ = dir.Remove(tmp)
		}
	}()
	if root {
		info, err := dir.Stat(".")
		if err != nil {
			return err
		}
		if owner, ok := info.Sys().(*syscall.Stat_t); ok && owner.Uid != 0 {
			if err := f.Chown(int(owner.Uid), int(owner.Gid)); err != nil {
				return err
			}
		}
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if err = content(f); err != nil {
		return err
	}
	if sync {
		if err = f.Sync(); err != nil {
			return err
		}
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = dir.Rename(tmp, name); err != nil {
		return err
	}
	if sync {
		// This makes the rename last. A file system that cannot sync a directory is not an error.
		if d, err := dir.Open("."); err == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	return nil
}

// WriteOnce creates path with content if it does not exist yet, atomically and without following symlinks.
// It reports whether this call created the file; when path already exists it leaves it untouched and returns (false, nil).
func WriteOnce(path string, content []byte) (created bool, err error) {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return false, err
	}
	dir, err := open(parent, true)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	if os.Geteuid() == 0 {
		info, err := dir.Stat(".")
		if err != nil {
			return false, err
		}
		if owner, ok := info.Sys().(*syscall.Stat_t); ok && owner.Uid != 0 {
			return false, fmt.Errorf("%s does not belong to root", parent)
		}
	}
	name := filepath.Base(path)
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return false, err
	}
	tmp := fmt.Sprintf("%s.%x%s", name, nonce, TempSuffix)
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return false, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		_ = dir.Remove(tmp)
	}()
	if _, err = f.Write(content); err != nil {
		return false, err
	}
	if err = f.Sync(); err != nil {
		return false, err
	}
	closed = true
	if err = f.Close(); err != nil {
		return false, err
	}
	if err = dir.Link(tmp, name); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	// This makes the link last. A file system that cannot sync a directory is not an error.
	if d, err := dir.Open("."); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return true, nil
}

// Read reads a file of at most so many bytes.
func Read(path string, most int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > most {
		return nil, fmt.Errorf("%s is no file of at most %d bytes", path, most)
	}
	return io.ReadAll(io.LimitReader(f, most))
}

// open opens a directory; strictly, it is one itself and no link to one.
func open(dir string, strict bool) (*os.Root, error) {
	if !strict {
		return os.OpenRoot(dir)
	}
	before, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	d, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if now, err := d.Stat("."); err != nil || !before.IsDir() || !os.SameFile(before, now) {
		_ = d.Close()
		return nil, fmt.Errorf("%s is no directory of its own", dir)
	}
	return d, nil
}
