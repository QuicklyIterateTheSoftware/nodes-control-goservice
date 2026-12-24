// Package service puts the agent on a machine with systemd, and takes it off again without a trace.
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

// Unit is the name of the systemd service.
const Unit = "nodes-agent.service"

//go:embed nodes-agent.service
var unit []byte

// UnitFile is the systemd unit.
func UnitFile() []byte { return unit }

// Service is the agent's place on a machine.
type Service struct {
	// Root is before every path; it is empty except in tests.
	Root string
	// Systemctl runs that command; nil is the real one.
	Systemctl func(args ...string) error
	// WSL2 says what kind of machine it is, for the advice.
	WSL2 bool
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

// StateDir is where systemd keeps the state of a service with a user of its own.
func (s Service) StateDir() string { return s.path("/var/lib/private/nodes-agent") }

// RuntimeDir has the status.
func (s Service) RuntimeDir() string { return s.path("/run/nodes-agent") }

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

// Stop stops the service when it is there.
func (s Service) Stop() error {
	if !s.Installed() {
		return nil
	}
	return s.systemctl("stop", Unit)
}

// Install copies the program and the unit to their places, and starts the service, also at each boot.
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
	for _, args := range [][]string{{"daemon-reload"}, {"enable", Unit}, {"restart", Unit}} {
		if err := s.systemctl(args...); err != nil {
			return err
		}
	}
	return nil
}

// Backup reads the program, the unit and the state of an installed service. The function that it returns puts them back
// and starts the service.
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
	return func() error {
		var errs []error
		for _, f := range files {
			if f.content == nil {
				continue // it was not there
			}
			if now, err := statefile.Read(f.path, maxFile); err != nil || !bytes.Equal(now, f.content) {
				errs = append(errs, write(f.path, bytes.NewReader(f.content), f.mode))
			}
		}
		return errors.Join(append(errs, s.systemctl("daemon-reload"), s.Restart())...)
	}, nil
}

const maxFile = 64 << 20

// Restart starts the service, anew if it runs.
func (s Service) Restart() error { return s.systemctl("restart", Unit) }

// Limit makes systemd hold the service to its memory limit. The unit calls it as root before each start.
func (s Service) Limit(mib int) error {
	return s.systemctl("set-property", "--runtime", Unit, fmt.Sprintf("MemoryMax=%dM", mib))
}

// Uninstall removes the service and everything that belongs to it. The tunnel device goes with the process. It asks for
// nothing that only a running agent needs, so not for Possible. Without a systemd the agent does not run as a service.
func (s Service) Uninstall() error {
	if s.Root == "" && os.Geteuid() != 0 {
		return errors.New("this needs root. Nothing was changed")
	}
	var errs []error
	systemd := s.systemdRuns()
	if systemd && s.Installed() {
		errs = append(errs, s.systemctl("disable", "--now", Unit))
		if errs[0] != nil {
			return errs[0] // it may still run: nothing is taken away from under it
		}
		errs = append(errs, s.systemctl("revert", Unit))
	}
	for _, p := range []string{
		s.path("/etc/systemd/system/multi-user.target.wants/" + Unit), s.unitFile(), s.unitFile() + ".d", s.path("/run/systemd/system.control/" + Unit + ".d"), s.StateDir(), s.path("/var/lib/nodes-agent"), s.RuntimeDir(), s.Binary(),
		// What the runner of qits-system keeps from an update.
		s.Binary() + ".old", s.Binary() + ".new", s.unitFile() + ".old", s.unitFile() + ".new",
	} {
		errs = append(errs, os.RemoveAll(p))
	}
	if systemd {
		errs = append(errs, s.systemctl("daemon-reload"))
	}
	return errors.Join(errs...)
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
