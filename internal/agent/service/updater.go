package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// UpdateUnit is the third service, which updates the program of the other two (internal/agent/update). It runs a program of its own, the keeper.
const UpdateUnit = "nodes-agent-update.service"

// UpdateInstallUnit is the detached transient unit that installs or repairs the third service in the background.
const UpdateInstallUnit = "nodes-agent-update-install.service"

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

// JournalVersion is that of the journal.
const JournalVersion = 1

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

// LockFile is what whoever changes the programs or the units has to lock. Old keepers and new programs share it, so it stays where it is (contract, section
// 12.1). Its directory is one of root alone, which each boot leaves there.
func (s Service) LockFile() string { return filepath.Join(s.UpdateDir(), "lock") }

// Lock is for join, install, uninstall and the third service. It waits so long for the others. It ends with the process, however that ends.
func (s Service) Lock(ctx context.Context, patience time.Duration) (unlock func(), err error) {
	for end := time.Now().Add(patience); ; {
		f, err := s.openLock()
		if err != nil {
			return nil, fmt.Errorf("the lock for changes of the agent: %w", err)
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			mine, err := f.Stat()
			if now, err2 := os.Lstat(s.LockFile()); err == nil && err2 == nil && os.SameFile(mine, now) {
				return func() { _ = f.Close() }, nil
			}
			_ = f.Close() // an uninstall has removed it meanwhile
		} else {
			_ = f.Close()
			if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
				return nil, fmt.Errorf("the lock for changes of the agent: %w", err)
			}
		}
		if ctx.Err() != nil || !time.Now().Before(end) {
			return nil, ErrBusy
		}
		time.Sleep(min(200*time.Millisecond, patience))
	}
}

// root is who this runs as; a test makes it somebody else.
var root = os.Geteuid

// openLock opens the file, and makes it where it is missing. Nobody but root may ever have it open, as whoever has can lock it: so one that is a link, or that
// others could open, is replaced. To lock one that is there needs neither space nor a disk that can be written to.
func (s Service) openLock() (*os.File, error) {
	private := func(info fs.FileInfo) bool {
		owner, ok := info.Sys().(*syscall.Stat_t)
		return ok && int(owner.Uid) == root() && info.Mode().Perm()&0o077 == 0
	}
	dir, path := s.UpdateDir(), s.LockFile()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err == nil && info.IsDir() && !private(info) {
		if err = os.Chmod(dir, 0o700); err == nil {
			info, err = os.Lstat(dir)
		}
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !private(info) {
		return nil, fmt.Errorf("%s is no directory of root alone", dir)
	}
	for range 3 {
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if errors.Is(err, fs.ErrNotExist) {
			f, err = os.OpenFile(path, os.O_RDONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
			if errors.Is(err, fs.ErrExist) {
				continue // somebody else was faster
			}
		}
		if err == nil {
			info, err := f.Stat()
			if err == nil && info.Mode().IsRegular() && private(info) {
				return f, nil
			}
			_ = f.Close()
		} else if !errors.Is(err, syscall.ELOOP) {
			return nil, err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%s is no file of root alone", path)
}

// Life is what the third service notes of itself, in a file beside its program: that this program ran with this unit, and how often it has started since it
// last ran for an hour or ended because it had to. An older or newer agent reads it to see whether the updates work here.
type Life struct {
	Keeper string `json:"keeper"` // the SHA-256 of the program
	Unit   string `json:"unit"`   // and of the unit
	Starts int    `json:"starts"`
}

// tooOften is how many starts in a row are those of an updater that does not work.
const tooOften = 5

// LifeFile is where that is.
func (s Service) LifeFile() string { return filepath.Join(s.UpdateDir(), "life.json") }

// Lives gives what is noted of the program and the unit that are there now; false when they have never run.
func (s Service) Lives() (Life, bool) {
	var was Life
	raw, err := statefile.Read(s.LifeFile(), 4096)
	if err != nil || json.Unmarshal(raw, &was) != nil {
		was = Life{}
	}
	keeper, err := sum(s.Keeper())
	unit, err2 := sum(s.UnitPath(UpdateUnit))
	is := Life{Keeper: keeper, Unit: unit, Starts: was.Starts}
	if err != nil || err2 != nil || is != was {
		return Life{Keeper: keeper, Unit: unit}, false
	}
	return is, true
}

func sum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// FileSHA256 returns the lowercase hex SHA-256 digest of the file at path.
func FileSHA256(path string) (string, error) { return sum(path) }

// updaterBlocked reports whether a person has disabled or masked the third service.
// When first is true, a missing unit file is expected and not blocked.
func (s Service) updaterBlocked(first bool) (bool, error) {
	info, err := os.Lstat(s.UnitPath(UpdateUnit))
	if errors.Is(err, fs.ErrNotExist) {
		return !first, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || !s.UpdaterEnabled() {
		return true, nil
	}
	return false, nil
}

// Staged is where a program is before it becomes the keeper, and where its trial runs it.
func (s Service) Staged() string { return filepath.Join(s.UpdateDir(), "new") }

// TrialUnit is a unit that is there only while a new program shows that it can be the third service.
const TrialUnit = "nodes-agent-update-trial.service"

// Trial is that unit: the one of the updates, with all its limits, but it runs the staged program once, as `update --try`, and its start ends with that. It is
// in no order with the network, whose own start can be what waits for it.
func Trial(unit []byte) []byte {
	var b strings.Builder
	for line := range strings.Lines(string(unit)) {
		if !strings.HasPrefix(line, "After=") && !strings.HasPrefix(line, "Before=") {
			b.WriteString(line)
		}
	}
	b.WriteString(`
[Unit]
CollectMode=inactive-or-failed

[Service]
Type=oneshot
Restart=no
ExecStart=
ExecStart=/var/lib/nodes-agent-update/new update --try
TimeoutStartSec=30
TimeoutStopSec=5
KillSignal=SIGKILL
`)
	return []byte(b.String())
}

// TrialFile is where a new program says why its trial has failed: systemd only says that it has. Without the file nothing is missing but the reason.
func (s Service) TrialFile() string { return filepath.Join(s.UpdateDir(), "trial") }

// TrialSays is err, or what the program itself has said.
func (s Service) TrialSays(err error) error {
	if raw, err2 := statefile.Read(s.TrialFile(), 4096); err2 == nil && len(raw) > 0 {
		return errors.New(string(raw))
	}
	return err
}

// try stages program and runs it with the unit of this one.
func (s Service) try(program string) error {
	path := s.UnitPath(TrialUnit)
	// Stop any leftover trial unit from a previously interrupted helper before replacing the staged
	// binary, removing its trial file, or reloading, so systemd cannot join an already-running start
	// job of an older staged program.
	_ = s.systemctl("stop", TrialUnit)
	defer os.Remove(path)
	_ = os.Remove(s.TrialFile())
	defer os.Remove(s.TrialFile())
	if err := replace(s.Staged(), program, 0o755); err != nil {
		return err
	}
	if err := write(path, bytes.NewReader(Trial(updateUnit)), 0o644); err != nil {
		return err
	}
	if err := s.systemctl("daemon-reload"); err != nil {
		return err
	}
	err := s.systemctl("start", TrialUnit)
	if err != nil { // else the installation goes on, and has a reload of its own
		err = s.TrialSays(err)
		_ = s.systemctl("stop", TrialUnit) // it may hang, and without its file it would have no limits
		_ = os.Remove(path)
		_ = s.systemctl("daemon-reload")
	}
	return err
}

// checkProof reports whether program is the installed one and has not proven itself yet, without changing anything on disk or calling systemctl.
// repair is true when proving is true and the keeper is damaged and can be restored from Back(s.Binary()).
func (s Service) checkProof(program string) (proving, repair bool, err error) {
	is, err := os.Stat(program)
	if err != nil {
		return false, false, err
	}
	back := Back(s.Binary())
	if now, err := os.Stat(s.Binary()); err != nil || !os.SameFile(is, now) || !there(back) {
		return false, false, nil
	}
	before, err := sum(back)
	if err != nil {
		return true, false, err
	}
	installed, err := sum(program)
	if err != nil {
		return true, false, err
	}
	keeper, _ := sum(s.Keeper())
	if installed == before || installed == keeper {
		return false, false, nil
	}
	if _, ran := s.Lives(); ran || keeper == before {
		return true, false, nil
	}
	var j struct {
		Old string `json:"old"`
	}
	if raw, err := statefile.Read(s.Journal(), 1<<20); err == nil && json.Unmarshal(raw, &j) == nil && j.Old != "" && j.Old != before {
		return true, false, nil // that copy is the damaged one
	}
	return true, true, nil
}

// inProof reports whether program is the installed one and has not proven itself: the one before is still beside it, and neither that one nor the keeper is
// the same. Then the updater is there to put the one before back, and program may not take its place. When the keeper is broken, it comes back from the one
// before, which is a copy of it unless the journal names another sum, and goes on where it was.
func (s Service) inProof(program string) (bool, error) {
	proving, repair, err := s.checkProof(program)
	if err != nil || !repair {
		return proving, err
	}
	if err := replace(s.Keeper(), Back(s.Binary()), 0o755); err != nil {
		return true, err
	}
	return true, s.systemctl("restart", "--no-block", UpdateUnit)
}

// NeedsUpdater reports whether InstallUpdater has work to do, without writing to the filesystem or calling systemctl.
func (s Service) NeedsUpdater(program string) (bool, error) {
	if !s.systemdRuns() {
		return false, errors.New("systemd does not run here")
	}
	first := !s.UpdaterInstalled()
	if blocked, err := s.updaterBlocked(first); blocked || err != nil {
		return false, err
	}
	proving, repair, err := s.checkProof(program)
	if err != nil {
		return false, err
	}
	if proving {
		return repair, nil
	}
	if !first {
		if life, ran := s.Lives(); ran && life.Starts < tooOften {
			return false, nil
		}
	}
	return true, nil
}

// handOver leaves of the journal what program has to know as the next keeper: the last offer, and whether it has failed.
func (s Service) handOver(program string) error {
	is, err := sum(program)
	if err != nil {
		return err
	}
	var j map[string]json.RawMessage
	var known struct {
		Version int `json:"version"`
		Offer   struct {
			SHA256 string `json:"sha256"`
		} `json:"offer"`
	}
	raw, err := statefile.Read(s.Journal(), 1<<20)
	if err == nil && json.Unmarshal(raw, &j) == nil && json.Unmarshal(raw, &known) == nil && known.Version == JournalVersion &&
		known.Offer.SHA256 != "" && known.Offer.SHA256 != is { // when it is the offered one, that has worked after all
		for _, name := range []string{"step", "units", "reason", "old", "waitSince"} {
			delete(j, name)
		}
		if raw, err = json.Marshal(j); err != nil {
			return err
		}
		return write(s.Journal(), bytes.NewReader(raw), 0o600)
	}
	return gone(s.Journal())
}

func gone(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// InstallUpdater installs the third service where it is missing, or where it does not work, with program as its first one, and starts it. One that works stays
// as it is, as it sees to its program and its unit itself; and so does one that a person has switched off or masked, and one that is just proving program
// (inProof). Whoever calls it has the lock.
//
// Nothing changes before program has shown that it can do it. Then it can be cut off anywhere: the next start of the network, or the next installation, sees that
// what is there has not run yet, and does it again. The unit comes last, and the link that starts it with the machine is there before: so a unit without the
// link is always one that a person has disabled.
func (s Service) InstallUpdater(program string) error {
	if !s.systemdRuns() {
		return errors.New("systemd does not run here")
	}
	path := s.UnitPath(UpdateUnit)
	first := !s.UpdaterInstalled()
	if blocked, err := s.updaterBlocked(first); blocked || err != nil {
		return err
	}
	if proving, err := s.inProof(program); proving || err != nil {
		return err
	}
	if !first {
		if life, ran := s.Lives(); ran && life.Starts < tooOften {
			return nil
		}
	}
	if err := os.MkdirAll(s.UpdateDir(), 0o700); err != nil {
		return err
	}
	defer os.Remove(s.Staged())
	if err := s.try(program); err != nil {
		return fmt.Errorf("this program cannot update the agent here: %w", err)
	}
	if blocked, err := s.updaterBlocked(first); blocked || err != nil {
		return err
	}
	if err := errors.Join(s.handOver(s.Staged()), gone(s.LifeFile())); err != nil {
		return err
	}
	if err := os.Rename(s.Staged(), s.Keeper()); err != nil {
		return err
	}
	if first {
		link := s.updateLink()
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			return err
		}
		if err := os.Symlink("/etc/systemd/system/"+UpdateUnit, link); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	if err := write(path, bytes.NewReader(updateUnit), 0o644); err != nil {
		return err
	}
	if err := s.systemctl("daemon-reload"); err != nil {
		return err
	}
	err := s.systemctl("restart", "--no-block", UpdateUnit)
	if blocked, _ := s.updaterBlocked(false); blocked {
		_ = s.systemctl("stop", UpdateUnit)
		return nil
	}
	return err
}

// stopUpdateInstall stops and clears the detached transient unit that installs or repairs the third service, ignoring errors when it is absent.
func (s Service) stopUpdateInstall() {
	_ = s.systemctl("stop", UpdateInstallUnit)
	_ = s.systemctl("reset-failed", UpdateInstallUnit)
}

// StopUpdater ends the third service and any background install helper for good, before the other two are taken off: they would bring them back.
func (s Service) StopUpdater() error {
	if !s.systemdRuns() {
		return nil
	}
	s.stopUpdateInstall()
	if !s.UpdaterInstalled() {
		return nil
	}
	return s.systemctl("disable", "--now", UpdateUnit)
}
