package cleanup

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// This file is the space for the notes of a run on a disk that is completely full: that is when somebody asks for one, and without its id on the disk nothing may go. A file that has nothing to
// say is there from before, and is removed when the notes find no space. Only a run does that: the regular looks would use it up before.

// reserveBytes is much more than the notes of a node have.
const reserveBytes = 1 << 20

func reserveFile(dir string) string { return filepath.Join(dir, "cleanup.reserve") }

func noSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// reserve makes the file when it is not there. While a run goes on its space is for the notes.
func (l *Loop) reserve() {
	if l.running() {
		return
	}
	file := reserveFile(l.host.StateDir())
	if i, err := os.Lstat(file); err == nil && i.Size() == reserveBytes {
		return
	}
	content := make([]byte, reserveBytes)
	_, _ = rand.Read(content) // a file system that compresses would keep no space for zeros
	if err := l.save(file, content); err != nil {
		l.log.Debug("no space can be kept for the notes of a clean-up", "error", err)
	}
}

// writeWithReserve is write, and once more with the space of the reserve. Somebody else can be faster: then it fails as before.
func (l *Loop) writeWithReserve() error {
	err := l.write()
	if noSpace(err) && os.Remove(reserveFile(l.host.StateDir())) == nil {
		err = l.write()
	}
	return err
}
