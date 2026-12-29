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
	trying     = []string{"stop " + TrialUnit, "daemon-reload", "start " + TrialUnit}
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
		t.Error("a journal without an offer is left")
	}

	// Masked by a person, with the link or without it.
	_ = os.Remove(s.UnitPath(UpdateUnit))
	_ = os.Symlink("/dev/null", s.UnitPath(UpdateUnit))
	begin(nil)
	_ = os.Remove(s.updateLink())
	begin(nil)
}

// When an old install helper is stopped after its try — between writing the keeper and writing/starting the unit —
// the next InstallUpdater recovers into a whole, consistent state (Keeper, UpdateUnit, LifeFile/Lives) matching the new binary.
func TestInstallUpdaterRecoversInterruptedBetweenKeeperAndUnit(t *testing.T) {
	newProgramFile := func(t *testing.T, body string) (string, string) {
		t.Helper()
		p := filepath.Join(t.TempDir(), "nodes-agent-new")
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		h, err := FileSHA256(p)
		if err != nil {
			t.Fatal(err)
		}
		return p, h
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, s Service, oldProgram string)
	}{
		{
			name: "first_install_stopped_after_keeper_before_link_and_unit",
			setup: func(t *testing.T, s Service, _ string) {
				if err := os.MkdirAll(s.UpdateDir(), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(s.Keeper(), []byte("old-agent"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "first_install_stopped_after_keeper_and_link_before_unit",
			setup: func(t *testing.T, s Service, _ string) {
				if err := os.MkdirAll(s.UpdateDir(), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(s.Keeper(), []byte("old-agent"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(s.updateLink()), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/etc/systemd/system/"+UpdateUnit, s.updateLink()); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "repair_stopped_after_life_removed_and_keeper_written_before_unit",
			setup: func(t *testing.T, s Service, _ string) {
				if err := os.MkdirAll(s.UpdateDir(), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(s.Keeper(), []byte("old-agent"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(s.updateLink()), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/etc/systemd/system/"+UpdateUnit, s.updateLink()); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(s.UnitPath(UpdateUnit), []byte("stale-unit"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "repair_with_stale_life_file_and_old_keeper_before_unit_update",
			setup: func(t *testing.T, s Service, _ string) {
				if err := os.MkdirAll(s.UpdateDir(), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(s.Keeper(), []byte("old-agent"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(s.updateLink()), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/etc/systemd/system/"+UpdateUnit, s.updateLink()); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(s.UnitPath(UpdateUnit), []byte("stale-unit"), 0o644); err != nil {
					t.Fatal(err)
				}
				// Stale life.json from an even older keeper that does not match the partially written files.
				if err := os.WriteFile(s.LifeFile(), []byte(`{"keeper":"0000","unit":"1111","starts":1}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "old_helper_interrupted_right_after_keeper_and_unit_before_restart",
			setup: func(t *testing.T, s Service, oldProgram string) {
				// Run a real InstallUpdater for oldProgram that fails on the post-write daemon-reload
				// (simulating termination right after Keeper and UpdateUnit are written, before restart).
				reloads := 0
				ctl := s.Systemctl
				s.Systemctl = func(args ...string) error {
					if args[0] == "daemon-reload" {
						reloads++
						if reloads == 2 {
							return errors.New("interrupted")
						}
					}
					return ctl(args...)
				}
				if err := s.InstallUpdater(oldProgram); err == nil {
					t.Fatal("expected simulated interruption after unit write")
				}
				if content(s.Keeper()) != "one" || !s.UpdaterEnabled() || there(s.LifeFile()) {
					t.Fatalf("unexpected partial state: keeper=%q enabled=%v life=%v", content(s.Keeper()), s.UpdaterEnabled(), there(s.LifeFile()))
				}
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, oldProgram, calls := updating(t)
			c.setup(t, s, oldProgram)

			newProgram, newHash := newProgramFile(t, "new-good-agent")
			*calls = nil

			need, err := s.NeedsUpdater(newProgram)
			if err != nil || !need {
				t.Fatalf("NeedsUpdater after interruption: need=%v err=%v", need, err)
			}
			if err := s.InstallUpdater(newProgram); err != nil {
				t.Fatalf("InstallUpdater recovery failed: %v", err)
			}
			if got := content(s.Keeper()); got != "new-good-agent" {
				t.Errorf("Keeper = %q, want %q", got, "new-good-agent")
			}
			if got := content(s.UnitPath(UpdateUnit)); got != string(UpdateUnitFile()) {
				t.Errorf("UpdateUnit mismatch: got %d bytes, want %d bytes", len(got), len(UpdateUnitFile()))
			}
			if !s.UpdaterEnabled() {
				t.Error("updater is not enabled after recovery")
			}
			if there(s.Staged()) || there(s.UnitPath(TrialUnit)) {
				t.Error("staged binary or trial unit left behind after recovery")
			}
			if there(s.LifeFile()) {
				t.Errorf("stale LifeFile remained after recovery: %q", content(s.LifeFile()))
			}
			if !slices.Equal(*calls, installing) {
				t.Errorf("systemctl calls = %q, want %q", *calls, installing)
			}

			unitHash, err := FileSHA256(s.UnitPath(UpdateUnit))
			if err != nil {
				t.Fatal(err)
			}
			life, ran := s.Lives()
			if ran || life.Keeper != newHash || life.Unit != unitHash || life.Starts != 0 {
				t.Errorf("Lives() before first start = %+v (ran=%v), want Keeper=%s Unit=%s Starts=0 ran=false", life, ran, newHash, unitHash)
			}

			// Once the recovered updater starts and records its life, Keeper, UpdateUnit, and LifeFile all match the new binary.
			lived(t, s, 1)
			life, ran = s.Lives()
			if !ran || life.Keeper != newHash || life.Unit != unitHash || life.Starts != 1 {
				t.Errorf("Lives() after first start = %+v (ran=%v), want Keeper=%s Unit=%s Starts=1 ran=true", life, ran, newHash, unitHash)
			}
			if need, err := s.NeedsUpdater(newProgram); err != nil || need {
				t.Errorf("NeedsUpdater after healthy start: need=%v err=%v", need, err)
			}
		})
	}
}

func TestInstallUpdaterRespectsDisableDuringAndAfterTry(t *testing.T) {
	t.Run("disabled_during_try_on_repair", func(t *testing.T) {
		s, program, calls := updating(t)
		if err := s.InstallUpdater(program); err != nil {
			t.Fatal(err)
		}
		lived(t, s, tooOften)
		_ = os.WriteFile(s.Keeper(), []byte("old-keeper"), 0o755)
		_ = os.WriteFile(s.UnitPath(UpdateUnit), []byte("old-unit"), 0o644)
		lifeBefore := content(s.LifeFile())
		_ = os.WriteFile(program, []byte("new-agent"), 0o755)

		ctl := s.Systemctl
		*calls = nil
		s.Systemctl = func(args ...string) error {
			if err := ctl(args...); err != nil {
				return err
			}
			if args[0] == "start" && args[1] == TrialUnit {
				// Simulate `systemctl disable --now nodes-agent-update` while s.try() runs.
				_ = os.Remove(s.updateLink())
			}
			return nil
		}

		if err := s.InstallUpdater(program); err != nil {
			t.Fatalf("InstallUpdater returned error on disable during try: %v", err)
		}
		if s.UpdaterEnabled() {
			t.Error("updater became enabled again")
		}
		if got := content(s.Keeper()); got != "old-keeper" {
			t.Errorf("keeper was replaced during disable: got %q", got)
		}
		if got := content(s.UnitPath(UpdateUnit)); got != "old-unit" {
			t.Errorf("unit file was overwritten during disable: got %q", got)
		}
		if got := content(s.LifeFile()); got != lifeBefore {
			t.Errorf("life file changed during disable: got %q, want %q", got, lifeBefore)
		}
		if there(s.Staged()) || there(s.UnitPath(TrialUnit)) {
			t.Error("staged binary or trial unit was left behind")
		}
		if !slices.Equal(*calls, trying) {
			t.Errorf("systemctl calls = %q, want %q (must not restart or enable)", *calls, trying)
		}
	})

	t.Run("masked_during_try_on_first_install", func(t *testing.T) {
		s, program, calls := updating(t)
		ctl := s.Systemctl
		s.Systemctl = func(args ...string) error {
			if err := ctl(args...); err != nil {
				return err
			}
			if args[0] == "start" && args[1] == TrialUnit {
				_ = os.Symlink("/dev/null", s.UnitPath(UpdateUnit))
			}
			return nil
		}

		if err := s.InstallUpdater(program); err != nil {
			t.Fatalf("InstallUpdater returned error on mask during first-install try: %v", err)
		}
		if there(s.Keeper()) || there(s.updateLink()) {
			t.Error("keeper or wants link was created despite mask during try")
		}
		if to, err := os.Readlink(s.UnitPath(UpdateUnit)); err != nil || to != "/dev/null" {
			t.Errorf("mask symlink was disturbed: to=%q err=%v", to, err)
		}
		if !slices.Equal(*calls, trying) {
			t.Errorf("systemctl calls = %q, want %q", *calls, trying)
		}
	})

	t.Run("disabled_between_post_try_and_restart_on_repair", func(t *testing.T) {
		s, program, calls := updating(t)
		if err := s.InstallUpdater(program); err != nil {
			t.Fatal(err)
		}
		lived(t, s, tooOften)
		_ = os.WriteFile(program, []byte("new-agent"), 0o755)

		ctl := s.Systemctl
		*calls = nil
		s.Systemctl = func(args ...string) error {
			if err := ctl(args...); err != nil {
				return err
			}
			if args[0] == "restart" && slices.Contains(args, UpdateUnit) {
				// Simulate `systemctl disable --now` racing right between Check #2 and restart.
				_ = os.Remove(s.updateLink())
			}
			return nil
		}

		if err := s.InstallUpdater(program); err != nil {
			t.Fatalf("InstallUpdater: %v", err)
		}
		if s.UpdaterEnabled() {
			t.Error("updater is still enabled")
		}
		want := append(slices.Clone(installing), "stop "+UpdateUnit)
		if !slices.Equal(*calls, want) {
			t.Errorf("systemctl calls = %q, want %q", *calls, want)
		}
		for _, c := range *calls {
			if strings.HasPrefix(c, "enable ") {
				t.Errorf("repair unexpectedly called systemctl enable: %q", *calls)
			}
		}
	})

	t.Run("disabled_between_post_try_and_restart_on_first_install", func(t *testing.T) {
		s, program, calls := updating(t)
		ctl := s.Systemctl
		s.Systemctl = func(args ...string) error {
			if err := ctl(args...); err != nil {
				return err
			}
			if args[0] == "restart" && slices.Contains(args, UpdateUnit) {
				_ = os.Remove(s.updateLink())
			}
			return nil
		}

		if err := s.InstallUpdater(program); err != nil {
			t.Fatalf("InstallUpdater: %v", err)
		}
		if s.UpdaterEnabled() {
			t.Error("updater is still enabled")
		}
		want := append(slices.Clone(installing), "stop "+UpdateUnit)
		if !slices.Equal(*calls, want) {
			t.Errorf("systemctl calls = %q, want %q", *calls, want)
		}
	})

	t.Run("repair_of_enabled_updater_does_not_call_enable_or_stop", func(t *testing.T) {
		s, program, calls := updating(t)
		if err := s.InstallUpdater(program); err != nil {
			t.Fatal(err)
		}
		lived(t, s, tooOften)
		_ = os.WriteFile(program, []byte("repaired"), 0o755)
		*calls = nil

		if err := s.InstallUpdater(program); err != nil {
			t.Fatalf("InstallUpdater repair: %v", err)
		}
		if !s.UpdaterEnabled() || content(s.Keeper()) != "repaired" {
			t.Errorf("enabled=%v keeper=%q", s.UpdaterEnabled(), content(s.Keeper()))
		}
		if !slices.Equal(*calls, installing) {
			t.Errorf("systemctl calls = %q, want %q", *calls, installing)
		}
	})
}

func TestNeedsUpdater(t *testing.T) {
	noSystemctl := func(t *testing.T, s *Service) {
		t.Helper()
		s.Systemctl = func(args ...string) error {
			t.Fatalf("NeedsUpdater called systemctl %q", args)
			return nil
		}
	}

	// Fresh machine: needs the updater, without writing anything or calling systemctl.
	s, program, _ := updating(t)
	noSystemctl(t, &s)
	need, err := s.NeedsUpdater(program)
	if err != nil || !need {
		t.Fatalf("fresh: need=%v err=%v", need, err)
	}
	if there(s.UpdateDir()) || s.UpdaterInstalled() {
		t.Fatal("NeedsUpdater wrote files on a fresh machine")
	}

	// Without systemd: reports the error without calling systemctl.
	noSys := s
	noSys.Root = t.TempDir()
	if need, err := noSys.NeedsUpdater(program); err == nil || need {
		t.Fatalf("without systemd: need=%v err=%v", need, err)
	}

	// Installed and healthy: does not need work.
	s, program, _ = updating(t)
	if err := s.InstallUpdater(program); err != nil {
		t.Fatal(err)
	}
	lived(t, s, 1)
	noSystemctl(t, &s)
	if need, err := s.NeedsUpdater(program); err != nil || need {
		t.Fatalf("healthy: need=%v err=%v", need, err)
	}

	// Disabled by a person: stays off even when broken.
	_ = os.Remove(s.updateLink())
	_ = os.WriteFile(s.Keeper(), []byte("broken"), 0o755)
	if need, err := s.NeedsUpdater(program); err != nil || need {
		t.Fatalf("disabled: need=%v err=%v", need, err)
	}

	// Masked by a person, with or without the wants link.
	_ = os.Remove(s.UnitPath(UpdateUnit))
	_ = os.Symlink("/dev/null", s.UnitPath(UpdateUnit))
	if need, err := s.NeedsUpdater(program); err != nil || need {
		t.Fatalf("masked without link: need=%v err=%v", need, err)
	}
	_ = os.Symlink("/etc/systemd/system/"+UpdateUnit, s.updateLink())
	if need, err := s.NeedsUpdater(program); err != nil || need {
		t.Fatalf("masked with link: need=%v err=%v", need, err)
	}

	// Broken updater conditions all require work.
	for name, breaks := range map[string]func(Service){
		"starts at tooOften":    func(s Service) { lived(t, s, tooOften) },
		"missing life file":     func(s Service) { _ = os.Remove(s.LifeFile()) },
		"corrupt life file":     func(s Service) { _ = os.WriteFile(s.LifeFile(), []byte("{"), 0o600) },
		"changed keeper binary": func(s Service) { _ = os.WriteFile(s.Keeper(), []byte("changed"), 0o755) },
		"missing keeper binary": func(s Service) { _ = os.Remove(s.Keeper()) },
		"changed unit file":     func(s Service) { _ = os.WriteFile(s.UnitPath(UpdateUnit), []byte("changed"), 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			s, program, _ := updating(t)
			if err := s.InstallUpdater(program); err != nil {
				t.Fatal(err)
			}
			lived(t, s, 0)
			breaks(s)
			noSystemctl(t, &s)
			if need, err := s.NeedsUpdater(program); err != nil || !need {
				t.Errorf("%s: need=%v err=%v", name, need, err)
			}
		})
	}

	// In-proof cases: healthy proof and mismatched old return false; damaged keeper returns true without mutating disk.
	for name, c := range map[string]struct {
		breaks func(Service)
		want   bool
	}{
		"proof healthy":               {func(Service) {}, false},
		"proof starts tooOften":       {func(s Service) { lived(t, s, tooOften) }, false},
		"proof missing life file":     {func(s Service) { _ = os.Remove(s.LifeFile()) }, false},
		"proof damaged keeper":        {func(s Service) { _ = os.WriteFile(s.Keeper(), []byte("dead"), 0o755) }, true},
		"proof damaged keeper & life": {func(s Service) { _ = os.WriteFile(s.Keeper(), []byte("dead"), 0o755); _ = os.Remove(s.LifeFile()) }, true},
		"proof mismatched old": {func(s Service) {
			_ = os.WriteFile(Back(s.Binary()), []byte("damaged-copy"), 0o755)
			_ = os.Remove(s.LifeFile())
		}, false},
		"proof over": {func(s Service) { _ = os.WriteFile(s.Keeper(), []byte("two"), 0o755) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, program, _ := updating(t)
			if err := s.InstallUpdater(program); err != nil {
				t.Fatal(err)
			}
			lived(t, s, 0)
			old, _ := sum(program)
			_ = os.WriteFile(s.Journal(), []byte(`{"version":1,"step":"proof","old":"`+old+`"}`), 0o600)
			_ = os.WriteFile(Back(program), []byte("one"), 0o755)
			_ = os.WriteFile(program, []byte("two"), 0o755)
			c.breaks(s)
			keeperBefore := content(s.Keeper())
			noSystemctl(t, &s)
			need, err := s.NeedsUpdater(program)
			if err != nil || need != c.want {
				t.Errorf("%s: need=%v (want %v) err=%v", name, need, c.want, err)
			}
			if content(s.Keeper()) != keeperBefore {
				t.Errorf("%s: NeedsUpdater modified keeper", name)
			}
		})
	}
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
		"in the middle of an update, and a person installs another one": func(s Service) {
			lived(t, s, tooOften)
			_ = os.WriteFile(s.Journal(), []byte(`{"version":1,"step":"proof"}`), 0o600)
			_ = os.WriteFile(Back(s.Binary()), []byte("before"), 0o755)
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
				there(s.Journal()) || !slices.Equal((*calls)[len(*calls)-len(installing):], installing) {
				t.Errorf("%s, %s: %v, the keeper is %q, %q", name, how, err, content(s.Keeper()), *calls)
			}
		}
	}
}

// The program that is being proven does not take the place of the updater, whoever calls it: `install` by hand with the installed program is the same.
func TestTheUpdaterStaysInAProof(t *testing.T) {
	for name, c := range map[string]struct {
		breaks func(Service)
		calls  []string
		keeper string
	}{
		"it works":                {func(Service) {}, nil, "one"},
		"it ends again and again": {func(s Service) { lived(t, s, tooOften) }, nil, "one"},
		"no note":                 {func(s Service) { _ = os.Remove(s.LifeFile()) }, nil, "one"},
		"the unit is another one": {func(s Service) { _ = os.WriteFile(s.UnitPath(UpdateUnit), []byte("x"), 0o644) }, nil, "one"},
		"the program is dead":     {func(s Service) { _ = os.WriteFile(s.Keeper(), []byte("x"), 0o755) }, []string{"restart --no-block " + UpdateUnit}, "one"},
		"the copy is dead":        {func(s Service) { _ = os.WriteFile(Back(s.Binary()), []byte("x"), 0o755) }, nil, "one"},
		"the copy and the note are dead": {func(s Service) {
			_ = os.WriteFile(Back(s.Binary()), []byte("x"), 0o755)
			_ = os.Remove(s.LifeFile())
		}, nil, "one"},
		"the program and the note are dead": {func(s Service) {
			_ = os.WriteFile(s.Keeper(), []byte("x"), 0o755)
			_ = os.Remove(s.LifeFile())
		}, []string{"restart --no-block " + UpdateUnit}, "one"},
		// It was kept a moment ago, and the copy of the one before is still there.
		"the proof is over": {func(s Service) { _ = os.WriteFile(s.Keeper(), []byte("two"), 0o755) }, installing, "two"},
		// Only the copy was made yet, or the one before is back.
		"it has not begun": {func(s Service) { _ = os.WriteFile(s.Binary(), []byte("one"), 0o755); lived(t, s, tooOften) }, installing, "one"},
	} {
		s, program, calls := updating(t)
		if err := s.InstallUpdater(program); err != nil {
			t.Fatal(err)
		}
		lived(t, s, 0)
		old, _ := sum(program)
		journal := `{"version":1,"step":"proof","old":"` + old + `"}`
		_ = os.WriteFile(s.Journal(), []byte(journal), 0o600)
		_ = os.WriteFile(Back(program), []byte("one"), 0o755)
		_ = os.WriteFile(program, []byte("two"), 0o755)
		c.breaks(s)
		*calls = nil
		if err := s.InstallUpdater(program); err != nil || content(s.Keeper()) != c.keeper || !slices.Equal(*calls, c.calls) {
			t.Errorf("%s: %v, the keeper is %q, %q", name, err, content(s.Keeper()), *calls)
		}
		if len(c.calls) < 2 && content(s.Journal()) != journal {
			t.Errorf("%s: the journal is %q", name, content(s.Journal()))
		}
	}
}

// An offer that has failed does not come again because another program sees to it.
func TestTheNextUpdaterKnowsWhatHasFailed(t *testing.T) {
	offer := func(program string) string {
		path := filepath.Join(t.TempDir(), "program")
		_ = os.WriteFile(path, []byte(program), 0o600)
		is, _ := sum(path)
		return `{"sha256":"` + is + `","offeredAt":"2026-12-29T09:00:00Z"}`
	}
	const failed = `{"offeredAt":"2026-12-29T09:00:00Z","reason":"x"}`
	for name, c := range map[string][2]string{
		"failed":                {`{"version":1,"offer":` + offer("bad") + `,"failed":` + failed + `}`, `{"failed":` + failed + `,"offer":` + offer("bad") + `,"version":1}`},
		"in the middle of it":   {`{"version":1,"step":"judge","reason":"y","units":{},"tries":2,"offer":` + offer("bad") + `}`, `{"offer":` + offer("bad") + `,"tries":2,"version":1}`},
		"while waiting":         {`{"version":1,"waitSince":"2026-12-29T10:00:00Z","tries":1,"offer":` + offer("bad") + `}`, `{"offer":` + offer("bad") + `,"tries":1,"version":1}`},
		"it is this program":    {`{"version":1,"offer":` + offer("good") + `,"failed":` + failed + `}`, ""},
		"damaged":               {`{"version":1,"offer":`, ""},
		"of another version":    {`{"version":2,"offer":` + offer("bad") + `}`, ""},
		"nothing was ever done": {`{"version":1}`, ""},
	} {
		s, program, _ := updating(t)
		_ = s.InstallUpdater(program)
		lived(t, s, tooOften)
		_ = os.WriteFile(s.Journal(), []byte(c[0]), 0o600)
		_ = os.WriteFile(program, []byte("good"), 0o755)
		if err := s.InstallUpdater(program); err != nil || content(s.Keeper()) != "good" || content(s.Journal()) != c[1] {
			t.Errorf("%s: %v, %s", name, err, content(s.Journal()))
		}
	}
}

// A trial that has failed names its reason, and is ended before its file is taken away, as it may hang.
func TestATrialThatFails(t *testing.T) {
	s, program, calls := updating(t)
	ctl := s.Systemctl
	started := false
	s.Systemctl = func(args ...string) error {
		_ = ctl(args...)
		switch args[0] {
		case "start":
			started = true
			_ = os.WriteFile(s.TrialFile(), []byte("it finds no disk"), 0o600)
			return errors.New("exit status 1")
		case "stop":
			if started && !there(s.UnitPath(TrialUnit)) {
				t.Error("stopped without its file")
			}
		}
		return nil
	}
	err := s.InstallUpdater(program)
	if err == nil || !strings.Contains(err.Error(), "it finds no disk") || !slices.Equal(*calls, append(slices.Clone(trying), "stop "+TrialUnit, "daemon-reload")) {
		t.Errorf("%v, %q", err, *calls)
	}
	if there(s.TrialFile()) || there(s.Staged()) || there(s.UnitPath(TrialUnit)) {
		t.Error("something is left")
	}
}

// A new trial stops any leftover trial unit before replacing the staged binary, writing the trial unit,
// reloading systemd, or starting the new trial, and ignores not-loaded errors when no prior trial exists.
func TestInstallUpdaterStopsLeftoverTrialBeforeStagingAndStarting(t *testing.T) {
	t.Run("stops_leftover_trial_before_writing_and_reloading", func(t *testing.T) {
		s, program, calls := updating(t)
		if err := os.MkdirAll(s.UpdateDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.Staged(), []byte("old-staged"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.UnitPath(TrialUnit), []byte("old-trial-unit"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.TrialFile(), []byte("old trial failure"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(program, []byte("new-program"), 0o755); err != nil {
			t.Fatal(err)
		}

		ctl := s.Systemctl
		sawStop := false
		sawReloadBeforeStart := false
		s.Systemctl = func(args ...string) error {
			switch {
			case args[0] == "stop" && args[1] == TrialUnit:
				if sawStop {
					t.Errorf("unexpected second stop of %s", TrialUnit)
				}
				sawStop = true
				if got := content(s.Staged()); got != "old-staged" {
					t.Errorf("staged binary overwritten before stopping old trial: got %q", got)
				}
				if got := content(s.UnitPath(TrialUnit)); got != "old-trial-unit" {
					t.Errorf("trial unit modified before stopping old trial: got %q", got)
				}
				if got := content(s.TrialFile()); got != "old trial failure" {
					t.Errorf("trial file removed before stopping old trial: got %q", got)
				}
			case args[0] == "daemon-reload" && !sawReloadBeforeStart:
				sawReloadBeforeStart = true
				if !sawStop {
					t.Error("daemon-reload ran before stopping leftover trial")
				}
				if got := content(s.Staged()); got != "new-program" {
					t.Errorf("staged binary before daemon-reload = %q, want %q", got, "new-program")
				}
				if got := content(s.UnitPath(TrialUnit)); got != string(Trial(updateUnit)) {
					t.Errorf("trial unit before daemon-reload was not rewritten")
				}
				if there(s.TrialFile()) {
					t.Error("stale trial file still present before daemon-reload")
				}
			case args[0] == "start" && args[1] == TrialUnit:
				if !sawStop || !sawReloadBeforeStart {
					t.Errorf("start ran out of order: sawStop=%v sawReload=%v", sawStop, sawReloadBeforeStart)
				}
				if got := content(s.Staged()); got != "new-program" {
					t.Errorf("staged binary at start = %q, want %q", got, "new-program")
				}
				if got := content(s.UnitPath(TrialUnit)); got != string(Trial(updateUnit)) {
					t.Errorf("trial unit at start was not rewritten")
				}
			}
			return ctl(args...)
		}

		if err := s.InstallUpdater(program); err != nil {
			t.Fatalf("InstallUpdater: %v", err)
		}
		if !slices.Equal(*calls, installing) {
			t.Errorf("systemctl calls = %q, want %q", *calls, installing)
		}
		if content(s.Keeper()) != "new-program" || !s.UpdaterEnabled() {
			t.Errorf("keeper=%q enabled=%v", content(s.Keeper()), s.UpdaterEnabled())
		}
		if there(s.Staged()) || there(s.UnitPath(TrialUnit)) || there(s.TrialFile()) {
			t.Error("trial artifacts left behind")
		}
	})

	t.Run("ignores_not_loaded_error_when_no_prior_trial", func(t *testing.T) {
		s, program, calls := updating(t)
		ctl := s.Systemctl
		s.Systemctl = func(args ...string) error {
			_ = ctl(args...)
			if args[0] == "stop" && args[1] == TrialUnit {
				return errors.New("Unit " + TrialUnit + " not loaded.")
			}
			return nil
		}

		if err := s.InstallUpdater(program); err != nil {
			t.Fatalf("InstallUpdater failed when stop returned not-loaded error: %v", err)
		}
		if !slices.Equal(*calls, installing) {
			t.Errorf("systemctl calls = %q, want %q", *calls, installing)
		}
		if content(s.Keeper()) != "one" || !s.UpdaterEnabled() {
			t.Errorf("keeper=%q enabled=%v", content(s.Keeper()), s.UpdaterEnabled())
		}
	})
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
	for _, line := range []string{"Type=oneshot", "Restart=no", "ExecStart=\nExecStart=/var/lib/nodes-agent-update/new update --try", "TimeoutStartSec=30", "KillSignal=SIGKILL"} {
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
	// The directory belongs to somebody else, who could put another lock there.
	root = func() int { return os.Geteuid() + 1 }
	defer func() { root = os.Geteuid }()
	if _, err := s.Lock(t.Context(), 0); err == nil || !strings.Contains(err.Error(), "no directory of root alone") {
		t.Errorf("a directory of somebody else: %v", err)
	}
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
	go func(s Service) {
		free, _ := s.Lock(context.Background(), 10*time.Second)
		waited <- free
	}(s)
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

// Both StopUpdater and Uninstall stop and reset the detached updater install helper, ignoring not-loaded errors.
func TestUninstallAndStopUpdaterStopInstallHelper(t *testing.T) {
	// StopUpdater stops the helper even when UpdateUnit is not installed yet (e.g. during retry backoff) and ignores not-loaded errors.
	s, program, calls := updating(t)
	ctl := s.Systemctl
	s.Systemctl = func(args ...string) error {
		_ = ctl(args...)
		if slices.Contains(args, UpdateInstallUnit) {
			return errors.New("Unit " + UpdateInstallUnit + " not loaded")
		}
		return nil
	}
	if err := s.StopUpdater(); err != nil {
		t.Fatalf("StopUpdater without UpdateUnit: %v", err)
	}
	wantStop := []string{"stop " + UpdateInstallUnit, "reset-failed " + UpdateInstallUnit}
	if !slices.Equal(*calls, wantStop) {
		t.Fatalf("StopUpdater without UpdateUnit calls = %q, want %q", *calls, wantStop)
	}

	// StopUpdater with UpdateUnit installed stops the helper first, then disables UpdateUnit.
	if err := s.Install(program); err != nil {
		t.Fatal(err)
	}
	*calls = nil
	if err := s.StopUpdater(); err != nil {
		t.Fatalf("StopUpdater with UpdateUnit: %v", err)
	}
	wantWithUnit := append(slices.Clone(wantStop), "disable --now "+UpdateUnit)
	if !slices.Equal(*calls, wantWithUnit) {
		t.Fatalf("StopUpdater with UpdateUnit calls = %q, want %q", *calls, wantWithUnit)
	}

	// Uninstall stops and resets the helper after Unit is stopped, and succeeds even when the helper unit is not loaded.
	*calls = nil
	if err := s.Uninstall(); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	stopIdx := slices.Index(*calls, "stop "+UpdateInstallUnit)
	resetIdx := slices.Index(*calls, "reset-failed "+UpdateInstallUnit)
	unitIdx := slices.Index(*calls, "disable --now "+Unit)
	if unitIdx < 0 || stopIdx <= unitIdx || resetIdx <= stopIdx {
		t.Fatalf("expected UpdateInstallUnit stop+reset after Unit disable, got %q", *calls)
	}

	// Without systemd running, StopUpdater makes zero systemctl calls.
	noSys := s
	noSys.Root = t.TempDir()
	*calls = nil
	if err := noSys.StopUpdater(); err != nil || len(*calls) != 0 {
		t.Fatalf("StopUpdater without systemd: err=%v calls=%q", err, *calls)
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
	// It starts the others while it is being stopped, and a unit in an order with them would hold that up.
	for _, unit := range []string{string(updateUnit), string(unit), string(dockerUnit)} {
		for line := range strings.Lines(unit) {
			if key, value, _ := strings.Cut(line, "="); (key == "After" || key == "Before") && (unit == string(updateUnit) && strings.Contains(value, "nodes-agent") || strings.Contains(value, UpdateUnit)) {
				t.Errorf("an order with the updates: %s", line)
			}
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
