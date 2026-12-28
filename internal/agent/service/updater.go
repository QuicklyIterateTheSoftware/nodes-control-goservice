package service

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// UpdateUnit is the third service, which updates the program of the other two (internal/agent/update). It runs a program of its own, the keeper.
const UpdateUnit = "nodes-agent-update.service"

//go:embed nodes-agent-update.service
var updateUnit []byte

// UpdateUnitFile is its systemd unit.
func UpdateUnitFile() []byte { return updateUnit }

// UnitPath is where the file of a unit is.
func (s Service) UnitPath(unit string) string { return s.path("/etc/systemd/system/" + unit) }

// UpdateDir is what the third service has of its own.
func (s Service) UpdateDir() string { return s.path("/var/lib/nodes-agent-update") }

// Keeper is the program that the third service runs: the last one that has proven itself. The units are in it, so it is a whole version.
func (s Service) Keeper() string { return filepath.Join(s.UpdateDir(), "nodes-agent") }

// Journal is where the third service notes what it is at. It is there from its first start on.
func (s Service) Journal() string { return filepath.Join(s.UpdateDir(), "state.json") }

// Back is where the third service keeps a copy of a file while another one is in its place. It is beside it, so that a renaming brings it back.
func Back(path string) string { return path + ".back" }

// Backs are all files that can have one.
func (s Service) Backs() []string {
	return []string{s.UnitPath(Unit), s.UnitPath(DockerUnit), s.Binary()}
}

func (s Service) updateLink() string {
	return s.path("/etc/systemd/system/multi-user.target.wants/" + UpdateUnit)
}

func there(path string) bool {
	_, err := os.Lstat(path) // a link is there, too: that is how a unit is masked
	return err == nil
}

// UpdaterInstalled reports whether the third service is there.
func (s Service) UpdaterInstalled() bool { return there(s.UnitPath(UpdateUnit)) }

// UpdaterEnabled reports whether it starts with the machine. A person ends that with `systemctl disable`.
func (s Service) UpdaterEnabled() bool { return s.UpdaterInstalled() && there(s.updateLink()) }

// ErrBusy is of a lock that somebody else has.
var ErrBusy = errors.New("the agent is being updated or installed at this moment. Nothing was changed. Try again in a minute")

// Lock is for whoever changes the programs or the units: join, install, uninstall and the third service. It waits so long for the others. The lock is
// on the directory of the program, which is always there and is never made anew. It ends with the process.
func (s Service) Lock(ctx context.Context, patience time.Duration) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(s.Binary()), 0o755); err != nil {
		return nil, err
	}
	dir, err := os.Open(filepath.Dir(s.Binary()))
	if err != nil {
		return nil, err
	}
	for end := time.Now().Add(patience); ; {
		err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = dir.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = dir.Close()
			return nil, err
		}
		if ctx.Err() != nil || !time.Now().Before(end) {
			_ = dir.Close()
			return nil, ErrBusy
		}
		time.Sleep(min(200*time.Millisecond, patience))
	}
}

// InstallUpdater installs the third service where it is missing, with program as its first one, and starts it. One that is there stays as it is: it sees
// to its program and its unit itself, and one that a person has switched off stays off. Whoever calls it has the lock.
//
// The unit comes last, and the link that starts it with the machine is there before: so a unit without the link is always one that a person has disabled.
func (s Service) InstallUpdater(program string) error {
	if !s.systemdRuns() {
		return errors.New("systemd does not run here")
	}
	first := !s.UpdaterInstalled()
	if first || !there(s.Keeper()) {
		if err := os.MkdirAll(s.UpdateDir(), 0o700); err != nil {
			return err
		}
		if first { // of one that was removed
			if err := os.Remove(s.Journal()); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		if err := replace(s.Keeper(), program, 0o755); err != nil {
			return err
		}
	}
	if first {
		if s.Root == "" { // some machines start no program from /var
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := exec.CommandContext(ctx, s.Keeper(), "version").Run(); err != nil {
				return fmt.Errorf("%s does not start: %w", s.Keeper(), err)
			}
		}
		link := s.updateLink()
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			return err
		}
		if err := os.Symlink("/etc/systemd/system/"+UpdateUnit, link); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := write(s.UnitPath(UpdateUnit), bytes.NewReader(updateUnit), 0o644); err != nil {
			return err
		}
	} else if !s.UpdaterEnabled() || there(s.Journal()) {
		return nil // switched off, or it has run, and from then on systemd sees to it
	}
	if err := s.systemctl("daemon-reload"); err != nil {
		return err
	}
	return s.systemctl("start", "--no-block", UpdateUnit)
}

// StopUpdater ends the third service for good, before the other two are taken off: it would bring them back.
func (s Service) StopUpdater() error {
	if !s.systemdRuns() || !s.UpdaterInstalled() {
		return nil
	}
	return s.systemctl("disable", "--now", UpdateUnit)
}
