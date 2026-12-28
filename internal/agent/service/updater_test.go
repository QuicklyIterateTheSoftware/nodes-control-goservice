package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

func content(path string) string { raw, _ := os.ReadFile(path); return string(raw) }

// lived is what an updater notes that has run with what is there now.
func lived(t *testing.T, s Service, starts int) {
	t.Helper()
	is, _ := s.Lives()
	is.Starts = starts
	raw, _ := json.Marshal(is)
	if err := os.WriteFile(s.LifeFile(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

var (
	trying     = []string{"daemon-reload", "start nodes-agent-update-trial.service"}
	installing = append(slices.Clone(trying), "daemon-reload", "restart --no-block nodes-agent-update.service")
)

func TestInstallTheUpdater(t *testing.T) {
	s, program, calls := updating(t)
	begin := func(want []string) {
		t.Helper()
		*calls = nil
		if err := s.InstallUpdater(program); err != nil || !slices.Equal(*calls, want) {
			t.Errorf("%v, %q", err, *calls)
		}
		if there(s.Staged()) || there(s.UnitPath(TrialUnit)) {
			t.Error("something is left")
		}
	}
	ctl := s.Systemctl
	s.Systemctl = func(args ...string) error {
		if args[0] == "start" && (content(s.UnitPath(TrialUnit)) != string(Trial(updateUnit)) || content(s.Staged()) != "one" || s.UpdaterInstalled()) {
			t.Error("it is installed before the trial, or the trial is of something else")
		}
		return ctl(args...)
	}
	begin(installing)
	s.Systemctl = ctl
	if content(s.Keeper()) != "one" || !s.UpdaterEnabled() {
		t.Errorf("the keeper is %q, enabled: %v", content(s.Keeper()), s.UpdaterEnabled())
	}
	if to, _ := os.Readlink(s.updateLink()); to != "/etc/systemd/system/nodes-agent-update.service" {
		t.Error(to)
	}
	begin(installing) // it was cut off before the start

	// It has run. Then its own files are its own, whatever program calls.
	lived(t, s, 1)
	_ = os.WriteFile(program, []byte("two"), 0o755)
	begin(nil)
	if content(s.Keeper()) != "one" {
		t.Errorf("the keeper is %q", content(s.Keeper()))
	}

	// `systemctl disable`: it stays off, also when it does not work.
	_ = os.Remove(s.updateLink())
	begin(nil)
	_ = os.WriteFile(s.Keeper(), []byte("broken"), 0o755)
	begin(nil)
	if s.UpdaterEnabled() || content(s.Keeper()) != "broken" {
		t.Error("it is on again")
	}

	// Taken off but for the link, as when that was cut off: it comes anew, without the journal of before.
	_ = os.Remove(s.UnitPath(UpdateUnit))
	_ = os.Symlink("/etc/systemd/system/nodes-agent-update.service", s.updateLink())
	_ = os.WriteFile(s.Journal(), []byte("{}"), 0o600)
	begin(installing)
	if there(s.Journal()) {
		t.Error("the journal of before is left")
	}

	// Masked by a person, with the link or without it.
	_ = os.Remove(s.UnitPath(UpdateUnit))
	_ = os.Symlink("/dev/null", s.UnitPath(UpdateUnit))
	begin(nil)
	_ = os.Remove(s.updateLink())
	begin(nil)
}

// However the updater is broken: whoever installs the next good agent mends it, and one that cannot do it changes nothing.
func TestABrokenUpdaterIsReplaced(t *testing.T) {
	for name, breaks := range map[string]func(Service){
		"the program is dead":     func(s Service) { _ = os.WriteFile(s.Keeper(), []byte("broken"), 0o755) },
		"the program is gone":     func(s Service) { _ = os.Remove(s.Keeper()) },
		"the unit is broken":      func(s Service) { _ = os.WriteFile(s.UnitPath(UpdateUnit), []byte("broken"), 0o644) },
		"it has never run":        func(s Service) { _ = os.Remove(s.LifeFile()) },
		"its note is damaged":     func(s Service) { _ = os.WriteFile(s.LifeFile(), []byte("{"), 0o600) },
		"it ends again and again": func(s Service) { lived(t, s, tooOften) },
		"in the middle of an update": func(s Service) {
			lived(t, s, tooOften)
			_ = os.WriteFile(s.Journal(), []byte(`{"step":"proof"}`), 0o600)
		},
	} {
		for how, install := range map[string]func(Service, string) error{"install": Service.Install, "start": Service.InstallUpdater} {
			s, program, calls := updating(t)
			if err := s.InstallUpdater(program); err != nil {
				t.Fatal(err)
			}
			lived(t, s, 0)
			breaks(s)
			keeper, unit := content(s.Keeper()), content(s.UnitPath(UpdateUnit))
			good := filepath.Join(t.TempDir(), "good")
			_ = os.WriteFile(good, []byte("good"), 0o755)

			ctl := s.Systemctl
			s.Systemctl = func(args ...string) error {
				_ = ctl(args...)
				if args[0] == "start" {
					return errors.New("no")
				}
				return nil
			}
			if err := s.InstallUpdater(good); err == nil || content(s.Keeper()) != keeper || content(s.UnitPath(UpdateUnit)) != unit || there(s.Staged()) || there(s.UnitPath(TrialUnit)) {
				t.Errorf("%s: %v, a program that cannot do it has changed something", name, err)
			}
			s.Systemctl, *calls = ctl, nil
			if err := install(s, good); err != nil || content(s.Keeper()) != "good" || content(s.UnitPath(UpdateUnit)) != string(updateUnit) ||
				there(s.Journal()) || !slices.Equal((*calls)[len(*calls)-4:], installing) {
				t.Errorf("%s, %s: %v, the keeper is %q, %q", name, how, err, content(s.Keeper()), *calls)
			}
		}
	}
}

// Wherever the installation or the replacement is cut off, a whole program is there with a unit that starts it, and the next one ends it.
func TestTheUpdaterIsInstalledInTheEnd(t *testing.T) {
	for _, replacing := range []bool{false, true} {
		for n := range installing {
			s, program, calls := updating(t)
			if replacing {
				_ = s.InstallUpdater(program)
				lived(t, s, tooOften)
				_ = os.WriteFile(program, []byte("two"), 0o755)
			}
			ctl := s.Systemctl
			*calls = nil
			s.Systemctl = func(args ...string) error {
				if len(*calls) == n {
					panic("cut off")
				}
				return ctl(args...)
			}
			func() {
				defer func() { _ = recover() }()
				_ = s.InstallUpdater(program)
			}()
			if s.UpdaterInstalled() && (content(s.Keeper()) == "" || content(s.UnitPath(UpdateUnit)) != string(updateUnit) || !s.UpdaterEnabled()) {
				t.Errorf("replacing %v, cut off at %d: the keeper is %q", replacing, n, content(s.Keeper()))
			}
			s.Systemctl, *calls = ctl, nil
			if err := s.InstallUpdater(program); err != nil || !s.UpdaterEnabled() || content(s.Keeper()) != content(program) || !slices.Equal(*calls, installing) {
				t.Errorf("replacing %v, cut off at %d: %v, %q", replacing, n, err, *calls)
			}
		}
	}
	// The new program is there, and still the old unit.
	s, program, _ := updating(t)
	_ = s.InstallUpdater(program)
	_ = os.Remove(s.LifeFile())
	_ = os.WriteFile(s.UnitPath(UpdateUnit), []byte("of before"), 0o644)
	if err := s.InstallUpdater(program); err != nil || content(s.UnitPath(UpdateUnit)) != string(updateUnit) {
		t.Error(err)
	}
	// Something else is in the way of a file.
	for _, path := range []string{"var/lib/nodes-agent-update", "etc/systemd/system/multi-user.target.wants", "etc/systemd/system/nodes-agent-update.service.tmp/x"} {
		s, program, _ := updating(t)
		_ = os.MkdirAll(filepath.Dir(filepath.Join(s.Root, path)), 0o755)
		_ = os.WriteFile(filepath.Join(s.Root, path), nil, 0o600)
		if err := s.InstallUpdater(program); err == nil {
			t.Errorf("%s: no error", path)
		}
		_ = os.RemoveAll(filepath.Join(s.Root, strings.TrimSuffix(path, "/x")))
		if err := s.InstallUpdater(program); err != nil || !s.UpdaterEnabled() {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestTheTrialUnit(t *testing.T) {
	text := string(Trial(updateUnit))
	unit, own, _ := strings.Cut(text, "\n[Unit]\nCollectMode=")
	for line := range strings.Lines(string(updateUnit)) {
		if has := strings.Contains(unit, line); has == strings.HasPrefix(line, "After=") {
			t.Errorf("%q: %v", line, has) // the start of the network can wait for it, so it must not wait for the network
		}
	}
	for _, line := range []string{"Type=oneshot", "Restart=no", "ExecStart=\nExecStart=/var/lib/nodes-agent-update/new update --try", "TimeoutStartSec=30"} {
		if !strings.Contains(own, "\n"+line+"\n") {
			t.Errorf("without %s", line)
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
	if s.LockFile() != filepath.Join(s.Root, "/var/lib/nodes-agent-update/lock") {
		t.Errorf("%s: the programs that are out there have it in another place", s.LockFile())
	}
}

// Whoever can open the lock can hold it, so nobody but root can.
func TestTheLockIsOfRootAlone(t *testing.T) {
	victim := filepath.Join(t.TempDir(), "victim")
	_ = os.WriteFile(victim, []byte("x"), 0o644)
	for name, before := range map[string]func(Service){
		"nothing is there":    func(Service) {},
		"others can open it":  func(s Service) { _ = os.WriteFile(s.LockFile(), nil, 0o600); _ = os.Chmod(s.LockFile(), 0o644) },
		"a link":              func(s Service) { _ = os.Symlink(victim, s.LockFile()) },
		"a link to nothing":   func(s Service) { _ = os.Symlink(victim+"2", s.LockFile()) },
		"a pipe":              func(s Service) { _ = syscall.Mkfifo(s.LockFile(), 0o600) },
		"an open directory":   func(s Service) { _ = os.Chmod(s.UpdateDir(), 0o777) },
		"no directory":        func(s Service) { _ = os.Remove(s.UpdateDir()) },
		"it is there already": func(s Service) { _ = os.WriteFile(s.LockFile(), nil, 0o600) },
	} {
		s, _, _ := updating(t)
		_ = os.MkdirAll(s.UpdateDir(), 0o700)
		before(s)
		unlock, err := s.Lock(t.Context(), 0)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		file, err := os.Lstat(s.LockFile())
		dir, err2 := os.Lstat(s.UpdateDir())
		if err != nil || err2 != nil || file.Mode() != 0o600 || dir.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", name, file.Mode(), dir.Mode())
		}
		unlock()
	}
	if there(victim + "2") {
		t.Error("made through the link")
	}
	s, _, _ := updating(t)
	_ = os.MkdirAll(filepath.Dir(s.UpdateDir()), 0o755)
	_ = os.Symlink(t.TempDir(), s.UpdateDir())
	if _, err := s.Lock(t.Context(), 0); err == nil || errors.Is(err, ErrBusy) {
		t.Errorf("a directory that is a link: %v", err)
	}
}

// Without space or with a read-only disk a lock that is there still works, and whoever has it and dies has it no more.
func TestTheLockOfSomebodyWhoIsGone(t *testing.T) {
	s, _, _ := updating(t)
	unlock, err := s.Lock(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	_ = os.Chmod(s.UpdateDir(), 0o500)
	if unlock, err = s.Lock(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	unlock()
	_ = os.Chmod(s.UpdateDir(), 0o700)

	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	holder := exec.Command(flock, "--no-fork", s.LockFile(), "sleep", "60")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		unlock, err := s.Lock(t.Context(), 0)
		if errors.Is(err, ErrBusy) {
			break
		}
		if err != nil || time.Now().After(end) {
			t.Fatal("it is not held", err)
		}
		unlock()
	}
	_ = holder.Process.Kill()
	_ = holder.Wait()
	if unlock, err = s.Lock(t.Context(), 0); err != nil {
		t.Error(err)
	} else {
		unlock()
	}
}

// Uninstall takes the lock away, last. Who waited for it does not have one that nobody else sees.
func TestTheLockAfterAnUninstall(t *testing.T) {
	s, program, _ := updating(t)
	if err := s.Install(program); err != nil {
		t.Fatal(err)
	}
	unlock, err := s.Lock(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan func(), 1)
	go func() {
		free, _ := s.Lock(context.Background(), 10*time.Second)
		waited <- free
	}()
	ctl := s.Systemctl
	s.Systemctl = func(args ...string) error {
		if !there(s.LockFile()) {
			t.Errorf("%q without the lock", args)
		}
		return ctl(args...)
	}
	if err := s.Uninstall(); err != nil || there(s.UpdateDir()) {
		t.Error(err)
	}
	free := <-waited // it has a new one at once, or after the end of the uninstall
	unlock()
	if free == nil {
		t.Fatal("it does not get the lock")
	}
	if _, err := s.Lock(t.Context(), 0); !errors.Is(err, ErrBusy) {
		t.Errorf("two have it: %v", err)
	}
	free()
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

// Each one who has the lock removes it at its end, as an uninstall does: never do two have one.
func TestTheLockIsNeverOfTwo(t *testing.T) {
	s, _, _ := updating(t)
	var have, had atomic.Int32
	var all sync.WaitGroup
	for range 4 {
		all.Go(func() {
			for end := time.Now().Add(2 * time.Second); had.Load() < 3000 && time.Now().Before(end); {
				unlock, err := s.Lock(context.Background(), 0)
				if err != nil {
					continue
				}
				if have.Add(1) != 1 {
					t.Error("two have the lock")
				}
				had.Add(1)
				runtime.Gosched()
				have.Add(-1)
				_ = os.Remove(s.LockFile()) // the last thing, as from here on there can be another one
				unlock()
			}
		})
	}
	all.Wait()
}
