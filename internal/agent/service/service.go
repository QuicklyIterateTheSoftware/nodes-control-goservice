// Package service puts the agent on a machine with systemd, and takes it off again without a trace: a program and three units.
package service

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	// Unit is the name of the systemd service.
	Unit = "nodes-agent.service"
	// DockerUnit is that of the second one, for the containers of the node. The first one never depends on it: what goes
	// wrong with it is said (Service.Warn), and nothing else.
	DockerUnit = "nodes-agent-docker.service"
)

//go:embed nodes-agent.service
var unit []byte

//go:embed nodes-agent-docker.service
var dockerUnit []byte

// UnitFile is the systemd unit.
func UnitFile() []byte { return unit }

// DockerUnitFile is the second one.
func DockerUnitFile() []byte { return dockerUnit }

// Service is the agent's place on a machine.
type Service struct {
	// Root is before every path; it is empty except in tests.
	Root string
	// Systemctl runs that command; nil is the real one.
	Systemctl func(args ...string) error
	// WSL2 says what kind of machine it is, for the advice.
	WSL2 bool
	// Warn is told what went wrong with the second unit or the third, which is no failure of anything here; nil tells nobody.
	Warn func(error)
}

// second tells of a failure of the second unit, or of the third.
func (s Service) second(doing string, err error) {
	if err != nil && s.Warn != nil {
		s.Warn(fmt.Errorf("%s: %w", doing, err))
	}
}

func (s Service) systemctl(args ...string) error {
	if s.Systemctl != nil {
		return s.Systemctl(args...)
	}
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s Service) path(p string) string { return filepath.Join(s.Root, p) }

// Binary is where the program is.
func (s Service) Binary() string { return s.path("/usr/local/bin/nodes-agent") }

func (s Service) unitFile() string { return s.path("/etc/systemd/system/" + Unit) }

func (s Service) dockerUnitFile() string { return s.path("/etc/systemd/system/" + DockerUnit) }

// StateDir is where systemd keeps the state of a service with a user of its own.
func (s Service) StateDir() string { return s.path("/var/lib/private/nodes-agent") }

// ConfigDir is where root keeps the control service's address and audience, separate from the unprivileged state directory.
func (s Service) ConfigDir() string { return s.path("/etc/nodes-agent") }

// ControlFile is the root-only file with the control service's address and audience.
func (s Service) ControlFile() string { return filepath.Join(s.ConfigDir(), "control.json") }

// RuntimeDir has the status.
func (s Service) RuntimeDir() string { return s.path("/run/nodes-agent") }

// DockerStateDir has the state of the second service, whose user is root.
func (s Service) DockerStateDir() string { return s.path("/var/lib/nodes-agent-docker") }

// DockerRuntimeDir has its status.
func (s Service) DockerRuntimeDir() string { return s.path("/run/nodes-agent-docker") }

func (s Service) systemdRuns() bool {
	_, err := os.Stat(s.path("/run/systemd/system"))
	return err == nil
}

// Possible reports why this machine cannot have the service, or nil.
func (s Service) Possible() error {
	if !s.systemdRuns() {
		if s.WSL2 {
			return errors.New("systemd is off in this WSL2, so nothing could start the agent. Nothing was changed. To switch it on, add these two lines to /etc/wsl.conf:\n\n  [boot]\n  systemd=true\n\nThen run `wsl --shutdown` on Windows (it ends everything that runs in WSL), open the machine again, and repeat")
		}
		return errors.New("systemd does not run here, so nothing could start the agent. In a container use `nodes-agent run`")
	}
	if s.Root == "" && os.Geteuid() != 0 {
		return errors.New("this needs root")
	}
	tun, err := os.OpenFile(s.path("/dev/net/tun"), os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("this machine can make no tunnel device: %w. Nothing was changed", err)
	}
	_ = tun.Close()
	return nil
}

// Installed reports whether the service is there.
func (s Service) Installed() bool {
	_, err := os.Stat(s.unitFile())
	return err == nil
}

// DockerInstalled reports whether the second service is there.
func (s Service) DockerInstalled() bool {
	_, err := os.Stat(s.dockerUnitFile())
	return err == nil
}

// Stop stops the service when it is there. The second one goes on: it only reads the state, and reads it again.
func (s Service) Stop() error {
	if !s.Installed() {
		return nil
	}
	return s.systemctl("stop", Unit)
}

// Install copies the program and the units to their places, and starts the services, also at each boot. An error is of the
// first one only.
func (s Service) Install(program string) error {
	// Join may have made it. For a state directory of root, systemd changes the owner at the start.
	if err := os.Chmod(filepath.Dir(s.StateDir()), 0o700); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := replace(s.Binary(), program, 0o755); err != nil {
		return err
	}
	if err := write(s.unitFile(), strings.NewReader(string(unit)), 0o644); err != nil {
		return err
	}
	if err := s.begin(Unit); err != nil {
		return err
	}
	err := os.MkdirAll(s.path("/srv"), 0o755)
	if err == nil {
		err = write(s.dockerUnitFile(), bytes.NewReader(dockerUnit), 0o644)
	}
	if err == nil {
		err = s.begin(DockerUnit)
	}
	s.second("the service for containers could not be started, and the network does not need it", err)
	s.second("the service that updates the agent could not be started, and the network does not need it", s.InstallUpdater(program))
	return nil
}

// begin starts a unit whose file is new.
func (s Service) begin(unit string) error {
	for _, args := range [][]string{{"daemon-reload"}, {"enable", unit}, {"restart", unit}} {
		if err := s.systemctl(args...); err != nil {
			return err
		}
	}
	return nil
}

// Backup reads the program, the units and the state of an installed service. The function that it returns puts them back
// and starts the services. The state of the second one is its own: neither a join nor an installation changes it.
func (s Service) Backup() (restore func() error, err error) {
	type file struct {
		path    string
		mode    fs.FileMode
		content []byte
	}
	files := []file{{path: s.Binary(), mode: 0o755}, {path: s.unitFile(), mode: 0o644}, {path: filepath.Join(s.StateDir(), "state.json"), mode: 0o600}}
	for i := range files {
		if files[i].content, err = statefile.Read(files[i].path, maxFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	control := s.ControlFile()
	controlContent, err := statefile.Read(control, maxFile)
	controlExisted := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	back := func(f file) error {
		if f.content == nil {
			return nil // it was not there
		}
		if now, err := statefile.Read(f.path, maxFile); err == nil && bytes.Equal(now, f.content) {
			return nil
		}
		return write(f.path, bytes.NewReader(f.content), f.mode)
	}
	docker := file{path: s.dockerUnitFile(), mode: 0o644}
	docker.content, err = statefile.Read(docker.path, maxFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.second("the unit for containers cannot be read, so it would not be put back", err)
	}
	return func() error {
		var errs []error
		for _, f := range files {
			errs = append(errs, back(f))
		}
		if controlExisted {
			if now, err := statefile.Read(control, maxFile); err != nil || !bytes.Equal(now, controlContent) {
				errs = append(errs, statefile.Write(control, controlContent))
			}
		} else {
			if err := os.Remove(control); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		err := errors.Join(append(errs, s.systemctl("daemon-reload"), s.Restart())...)
		if docker.content != nil {
			again := back(docker)
			if again == nil {
				again = errors.Join(s.systemctl("daemon-reload"), s.systemctl("restart", DockerUnit))
			}
			s.second("the service for containers could not be started again", again)
		}
		return err
	}, nil
}

const maxFile = 64 << 20

// UseOff takes away the routes to the shared networks, at once and until an admin tries them again. The agent is stopped for it, so it
// works with one that hangs, too, and what forget writes is not written over. When forget fails, the agent stays off, and one that a person
// has stopped stays off, too. started says whether it runs again.
func (s Service) UseOff(forget func(stateDir string) error) (started bool, err error) {
	if !s.Installed() {
		return false, errors.New("the agent is not installed as a service here. In a container, end the container: its routes go with it")
	}
	// "inactive" is only what was stopped: one that crashes is "activating" or "failed".
	was := s.systemctl("is-active", Unit)
	stopped := was != nil && strings.HasSuffix(was.Error(), " inactive")
	if err := s.Stop(); err != nil {
		return false, err
	}
	if err := forget(s.StateDir()); err != nil {
		return false, fmt.Errorf("the routes are gone, and the agent stays off, because it would make them again: %w", err)
	}
	if stopped {
		return false, nil
	}
	if err := s.Restart(); err != nil {
		return false, err
	}
	return true, nil
}

// Restart starts the service, anew if it runs.
func (s Service) Restart() error { return s.systemctl("restart", Unit) }

// Limit makes systemd hold the service to its memory limit. The unit calls it as root before each start.
func (s Service) Limit(mib int) error {
	return s.systemctl("set-property", "--runtime", Unit, fmt.Sprintf("MemoryMax=%dM", mib))
}

// Uninstall removes the services and everything that belongs to them, but no container. The tunnel device goes with the process. It asks for
// nothing that only a running agent needs, so not for Possible. Without a systemd the agent does not run as a service.
func (s Service) Uninstall() error {
	if s.Root == "" && os.Geteuid() != 0 {
		return errors.New("this needs root. Nothing was changed")
	}
	systemd := s.systemdRuns()
	errs, stopped := s.remove(UpdateUnit, systemd) // first: it would bring the others back
	if !stopped {
		return errors.Join(errs...)
	}
	more, stopped := s.remove(Unit, systemd)
	errs = append(errs, more...)
	if !stopped {
		return errors.Join(errs...) // it may still run: nothing is taken away from under it
	}
	if systemd {
		s.stopUpdateInstall()
	}
	more, stopped = s.remove(DockerUnit, systemd)
	errs = append(errs, more...)
	paths := []string{s.UnitPath(TrialUnit), s.UnitPath(TrialUnit) + statefile.TempSuffix, s.Keeper(), s.Journal(), s.LifeFile(), s.Staged(),
		s.StateDir(), s.path("/var/lib/nodes-agent"), s.ConfigDir(), s.RuntimeDir(),
		// What the runner of qits-system keeps from an update.
		s.Binary() + ".old", s.Binary() + ".new", s.Binary() + ".swap", s.unitFile() + ".old", s.unitFile() + ".new",
		// What the runner keeps of the second unit: a copy of the old one, or a mark that there was none.
		s.dockerUnitFile() + ".old", s.dockerUnitFile() + ".absent"}
	for _, p := range s.Backs() {
		paths = append(paths, Back(p), Back(p)+statefile.TempSuffix, p+statefile.TempSuffix)
	}
	if stopped { // else the program stays, too: it is how to try again
		paths = append(paths, s.DockerStateDir(), s.DockerRuntimeDir(), s.Binary())
	}
	for _, p := range paths {
		errs = append(errs, os.RemoveAll(p))
	}
	if systemd {
		errs = append(errs, s.systemctl("daemon-reload"))
	}
	// Last, as the lock is in it: from here on somebody else can have it.
	return errors.Join(append(errs, os.RemoveAll(s.UpdateDir()))...)
}

// remove stops a unit and removes what systemd has of it. When it does not stop, it stays.
func (s Service) remove(unit string, systemd bool) (errs []error, stopped bool) {
	file := s.path("/etc/systemd/system/" + unit)
	if _, err := os.Stat(file); systemd && err == nil {
		if err := s.systemctl("disable", "--now", unit); err != nil {
			return []error{err}, false
		}
		errs = append(errs, s.systemctl("revert", unit))
	}
	for _, p := range []string{s.path("/etc/systemd/system/multi-user.target.wants/" + unit), file, file + ".d", s.path("/run/systemd/system.control/" + unit + ".d")} {
		errs = append(errs, os.RemoveAll(p))
	}
	return errs, true
}

// replace copies a program over another that may run.
func replace(to, from string, mode fs.FileMode) error {
	a, err := os.Stat(from)
	if err != nil {
		return err
	}
	if b, err := os.Stat(to); err == nil && os.SameFile(a, b) {
		return nil
	}
	f, err := os.Open(from)
	if err != nil {
		return err
	}
	defer f.Close()
	return write(to, f, mode)
}

func write(to string, from io.Reader, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	return statefile.Replace(to, mode, func(f io.Writer) error {
		_, err := io.Copy(f, from)
		return err
	})
}
