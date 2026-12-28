package service

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func updating(t *testing.T) (s Service, program string, calls *[]string) {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"run/systemd/system", "etc/systemd/system", "usr/local/bin"} {
		_ = os.MkdirAll(filepath.Join(root, dir), 0o755)
	}
	program = filepath.Join(root, "usr/local/bin/nodes-agent")
	_ = os.WriteFile(program, []byte("one"), 0o755)
	calls = &[]string{}
	return Service{Root: root, Systemctl: func(args ...string) error { *calls = append(*calls, strings.Join(args, " ")); return nil }}, program, calls
}

func TestInstallTheUpdater(t *testing.T) {
	started := []string{"daemon-reload", "start --no-block nodes-agent-update.service"}
	s, program, calls := updating(t)
	begin := func(want []string) {
		t.Helper()
		*calls = nil
		if err := s.InstallUpdater(program); err != nil || !slices.Equal(*calls, want) {
			t.Errorf("%v, %q", err, *calls)
		}
	}
	begin(started)
	if raw, _ := os.ReadFile(s.Keeper()); string(raw) != "one" || !s.UpdaterEnabled() {
		t.Errorf("the keeper is %q, enabled: %v", raw, s.UpdaterEnabled())
	}
	if to, _ := os.Readlink(s.updateLink()); to != "/etc/systemd/system/nodes-agent-update.service" {
		t.Error(to)
	}
	begin(started) // it was cut off before the start
	_ = os.WriteFile(s.Journal(), []byte("{}"), 0o600)

	// It has run. Then its own files are its own, whatever program calls.
	_ = os.WriteFile(program, []byte("two"), 0o755)
	begin(nil)
	if raw, _ := os.ReadFile(s.Keeper()); string(raw) != "one" {
		t.Errorf("the keeper is %q", raw)
	}
	_ = os.Remove(s.Keeper()) // lost
	begin(nil)
	if raw, _ := os.ReadFile(s.Keeper()); string(raw) != "two" {
		t.Errorf("the keeper is %q", raw)
	}

	// `systemctl disable`, and it was never started: it stays off.
	_ = os.Remove(s.updateLink())
	_ = os.Remove(s.Journal())
	begin(nil)
	if s.UpdaterEnabled() {
		t.Error("it is on again")
	}

	// Taken off but for the link, as when that was cut off: it comes anew, without the journal of before.
	_ = os.Remove(s.UnitPath(UpdateUnit))
	_ = os.Symlink("/etc/systemd/system/nodes-agent-update.service", s.updateLink())
	_ = os.WriteFile(s.Journal(), []byte("{}"), 0o600)
	begin(started)
	if there(s.Journal()) {
		t.Error("the journal of before is left")
	}

	// Masked by a person.
	_ = os.Remove(s.UnitPath(UpdateUnit))
	_ = os.Remove(s.updateLink())
	_ = os.Symlink("/dev/null", s.UnitPath(UpdateUnit))
	begin(nil)
}

// Wherever the installation is cut off, the next one ends it.
func TestTheUpdaterIsInstalledInTheEnd(t *testing.T) {
	for _, broken := range []string{"var/lib/nodes-agent-update", "etc/systemd/system/multi-user.target.wants", "etc/systemd/system/nodes-agent-update.service.tmp/x", "reload", "start"} {
		s, program, calls := updating(t)
		ctl := s.Systemctl
		if strings.Contains(broken, "/") { // something else is in the way
			path := filepath.Join(s.Root, broken)
			_ = os.MkdirAll(filepath.Dir(path), 0o755)
			_ = os.WriteFile(path, nil, 0o600)
		}
		s.Systemctl = func(args ...string) error {
			if strings.Contains(args[0], broken) {
				return errors.New("no")
			}
			return ctl(args...)
		}
		if err := s.InstallUpdater(program); err == nil {
			t.Errorf("%s: no error", broken)
		}
		if strings.Contains(broken, "/") {
			_ = os.RemoveAll(filepath.Join(s.Root, strings.TrimSuffix(broken, "/x")))
		}
		s.Systemctl, *calls = ctl, nil
		if err := s.InstallUpdater(program); err != nil || !s.UpdaterEnabled() || len(*calls) != 2 {
			t.Errorf("%s: %v, %q", broken, err, *calls)
		}
	}
}

func TestTheLock(t *testing.T) {
	s, _, _ := updating(t)
	unlock, err := s.Lock(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(t.Context(), 0); !errors.Is(err, ErrBusy) {
		t.Error(err)
	}
	time.AfterFunc(100*time.Millisecond, unlock)
	again, err := s.Lock(t.Context(), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	again()
}

// Without a stopped updater nothing else is taken off: it would bring the others back.
func TestUninstallEndsTheUpdaterFirst(t *testing.T) {
	s, program, calls := updating(t)
	if err := s.Install(program); err != nil {
		t.Fatal(err)
	}
	*calls = nil
	ctl := s.Systemctl
	s.Systemctl = func(args ...string) error {
		_ = ctl(args...)
		return errors.New("no")
	}
	if err := s.Uninstall(); err == nil || !s.Installed() || !s.UpdaterInstalled() || !slices.Equal(*calls, []string{"disable --now nodes-agent-update.service"}) {
		t.Errorf("%v, %q", err, *calls)
	}
}

// What it may do, being root: more than this needs a reason.
func TestTheRightsOfTheUpdateUnit(t *testing.T) {
	text := "\n" + string(UpdateUnitFile())
	for _, line := range []string{
		"ExecStart=/var/lib/nodes-agent-update/nodes-agent update", "CapabilityBoundingSet=CAP_DAC_READ_SEARCH", "NoNewPrivileges=yes", "ProtectSystem=strict",
		"ReadWritePaths=/usr/local/bin /etc/systemd/system", "ProtectHome=yes", "StateDirectory=nodes-agent-update", "StateDirectoryMode=0700",
		"Restart=always", "StartLimitIntervalSec=0", "KillMode=mixed", "MemoryMax=128M",
	} {
		if strings.Count(text, "\n"+line+"\n") != 1 {
			t.Errorf("without %s", line)
		}
	}
	for _, not := range []string{"\nAmbientCapabilities", "=+", "\nUser=", "docker"} {
		if strings.Contains(text, not) {
			t.Errorf("with %q", not)
		}
	}
	if strings.Count(text, "\nReadWritePaths") != 1 || strings.Count(text, "\nExec") != 1 {
		t.Error("more paths, or another command")
	}
}
