package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	atStart        = "NODES_AGENT_TEST_START"
	atRetryTimeout = "NODES_AGENT_TEST_RETRY_TIMEOUT"
	atRetryDelay   = "NODES_AGENT_TEST_RETRY_DELAY"
)

// joined is a machine that is a node, with all three services.
func joined(t *testing.T) *place {
	t.Helper()
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	client = &http.Client{Transport: toService{e.URL}}
	t.Cleanup(func() { client = nil })
	p := newPlace(t)
	var out bytes.Buffer
	if code := run([]string{"join", "--url", "https://nodes." + testkit.Domain}, strings.NewReader(e.Token(t, "laptop")+"\n"), &out, &out, p.Service); code != 0 {
		t.Fatal(out.String())
	}
	if !strings.Contains(out.String(), "The agent updates itself") || !p.UpdaterEnabled() || p.calls[len(p.calls)-1] != "restart" {
		t.Errorf("%q\n%s", p.calls, out.String())
	}
	return p
}

func TestTheCommandsOfTheUpdates(t *testing.T) {
	p := joined(t)
	call := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := run(args, nil, &out, &out, p.Service)
		return code, out.String()
	}
	for _, args := range [][]string{
		{"update", "now"},
		{"update", "--install", "--check"},
		{"update", "--try", "--check"},
		{"update", "--retry"},
		{"update", "--retry", "--check"},
		{"update", "--retry", "--try"},
		{"update", "--install", "--retry", "--check"},
		{"update", "--install", "--retry", "--try"},
		{"update", "--x"},
		{"unit", "x"},
	} {
		if code, out := call(args...); code != 2 || !strings.Contains(out, "nodes-agent join --url") {
			t.Errorf("%q: %d", args, code)
		}
	}
	if code, out := call("unit", "update"); code != 0 || out != string(service.UpdateUnitFile()) {
		t.Errorf("%d %s", code, out)
	}
	if raw, _ := os.ReadFile(p.Keeper()); len(raw) == 0 {
		t.Error("no keeper")
	}

	// Somebody else is at the program: a person is told so, and nothing changes. The start of the network does not wait.
	unlock, err := p.Lock(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	busy = 10 * time.Millisecond
	t.Cleanup(func() { busy = time.Minute })
	p.calls = nil
	if code, out := call("install"); code != 1 || !strings.Contains(out, "Nothing was changed") || p.calls != nil {
		t.Errorf("%d %s, %q", code, out, p.calls)
	}
	if code, out := call("update", "--install"); code != 0 || out != "" || p.calls != nil {
		t.Errorf("%d %s", code, out)
	}
	unlock()

	// An installation by a person leaves the keeper to the third service, and one that is switched off stays off.
	_ = os.Remove(filepath.Join(p.Root, "etc/systemd/system/multi-user.target.wants", service.UpdateUnit))
	p.calls = nil
	if code, out := call("install"); code != 0 || strings.Contains(out, "updates itself") || slices.Contains(p.calls, "start") {
		t.Errorf("%d %s", code, out)
	}
	if code, out := call("uninstall"); code != 0 || p.UpdaterInstalled() || p.Installed() {
		t.Errorf("%d %s", code, out)
	}
	if _, err := os.Stat(p.UpdateDir()); err == nil {
		t.Error("the keeper is left")
	}
}

// A node that has joined before there was a file of root for the address of the control service: the updater may not write it, so the start line does, before
// the trial of the updater needs it.
func TestTheStartLineWritesTheAddressForTheUpdater(t *testing.T) {
	if strings.Contains(string(service.UpdateUnitFile()), "/etc/nodes-agent") {
		t.Fatal("the updater may write it itself")
	}
	p := joined(t)
	for _, path := range []string{p.ControlFile(), p.UnitPath(service.UpdateUnit), p.Keeper()} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	tried := false
	s := p.Service
	s.Systemctl = func(args ...string) error {
		if args[0] == "start" && args[1] == service.TrialUnit {
			_, err := agent.LoadControl(p.ControlFile())
			tried = err == nil
		}
		return nil
	}
	if err := installUpdater(t.Context(), s, time.Minute); err != nil || !tried || !p.UpdaterInstalled() {
		t.Errorf("%v, the file is there at the trial: %v", err, tried)
	}
}

// The network starts only when this has ended, so it ends, whatever hangs. That a failure and a missing program do not matter is the "-" in the unit.
func TestTheStartOfTheNetworkIsNeverHeldUp(t *testing.T) {
	p := newPlace(t)
	p.Systemctl = func(...string) error { select {} }
	begin := time.Now()
	if err := installUpdater(t.Context(), p.Service, 100*time.Millisecond); err == nil || time.Since(begin) > 5*time.Second {
		t.Errorf("%v after %s", err, time.Since(begin))
	}
	p = newPlace(t)
	p.Systemctl = func(...string) error { return errors.New("no") }
	if err := installUpdater(t.Context(), p.Service, time.Minute); err == nil {
		t.Error("no error")
	}

	// Somebody has the lock, as during an exchange, which is what starts the network then.
	p = newPlace(t)
	unlock, err := p.Lock(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	begin = time.Now()
	if err := installUpdater(t.Context(), p.Service, 10*time.Second); err != nil || time.Since(begin) > 2*time.Second || p.UpdaterInstalled() {
		t.Errorf("with the lock of somebody else: %v after %s", err, time.Since(begin))
	}
	unlock()

	// The whole program, with a systemctl or systemd-run that hangs with a child of its own, or is not there.
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	hangScript := "#!/bin/sh\n" + sleepBin + " 60\n"
	cases := map[string]map[string]string{
		"systemctl hangs":   {"systemctl": hangScript},
		"systemd-run hangs": {"systemd-run": hangScript},
		"missing":           {},
	}
	for name, bins := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, bin := newPlace(t), t.TempDir()
			for tool, script := range bins {
				if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), atStart+"="+p.Root, "PATH="+bin)
			begin := time.Now()
			out, err := cmd.CombinedOutput()
			if took := time.Since(begin); took > starting+5*time.Second || err == nil {
				t.Errorf("%s: %v after %s, %s", name, err, took, out)
			}
			if p.UpdaterInstalled() { // nobody has seen that it can run
				t.Errorf("%s: it is installed", name)
			}
		})
	}
}

func markUpdaterHealthy(t *testing.T, s service.Service) {
	t.Helper()
	life, _ := s.Lives()
	life.Starts = 1
	raw, err := json.Marshal(life)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.LifeFile(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInstallUpdaterFastPathAndHandoff(t *testing.T) {
	// Verify systemd-run argument construction: fixed unit name, hash-tagged description, and NO PartOf= so crash-loops never interrupt it.
	const testHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	args := updaterInstallUnitArgs("/usr/local/bin/nodes-agent", testHash)
	wantArgs := []string{
		"--quiet",
		"--no-block",
		"--collect",
		"--unit=" + service.UpdateInstallUnit,
		"--description=Install nodes-agent updater (" + testHash + ")",
		"-p", "KillMode=mixed",
		"-p", "TimeoutStopSec=30",
		"-p", "Environment=GOMEMLIMIT=32MiB",
		"/usr/local/bin/nodes-agent", "update", "--install", "--retry",
	}
	if !slices.Equal(args, wantArgs) {
		t.Fatalf("updaterInstallUnitArgs = %q, want %q", args, wantArgs)
	}
	for _, arg := range args {
		if strings.Contains(arg, "PartOf=") {
			t.Fatalf("updaterInstallUnitArgs must not set PartOf=: %q", args)
		}
	}

	// Fast path: healthy updater makes zero systemd-run and zero systemctl calls.
	p := joined(t)
	markUpdaterHealthy(t, p.Service)
	p.calls = nil
	var launched atomic.Int32
	startUpdaterInstall = func(context.Context, string) error {
		launched.Add(1)
		return nil
	}
	t.Cleanup(func() { startUpdaterInstall = nil })
	if err := installUpdater(t.Context(), p.Service, 10*time.Second); err != nil {
		t.Fatalf("healthy fast path: %v", err)
	}
	if launched.Load() != 0 || len(p.calls) != 0 {
		t.Fatalf("healthy fast path called launch=%d systemctl=%q", launched.Load(), p.calls)
	}

	// Missing/broken updater: hands off via startUpdaterInstall without holding s.Lock and without calling systemctl.
	_ = os.Remove(p.UnitPath(service.UpdateUnit))
	p.calls = nil
	var lockFreeDuringLaunch bool
	startUpdaterInstall = func(ctx context.Context, program string) error {
		launched.Add(1)
		if program == "" {
			t.Error("empty program passed to startUpdaterInstall")
		}
		unlock, err := p.Lock(ctx, 0)
		if err == nil {
			lockFreeDuringLaunch = true
			unlock()
		}
		return nil
	}
	if err := installUpdater(t.Context(), p.Service, 10*time.Second); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if launched.Load() != 1 || !lockFreeDuringLaunch || len(p.calls) != 0 {
		t.Fatalf("handoff: launched=%d lockFree=%v systemctl=%q", launched.Load(), lockFreeDuringLaunch, p.calls)
	}

	// Missing systemd-run (exec.ErrNotFound): falls back inline and installs the updater.
	startUpdaterInstall = func(context.Context, string) error {
		return exec.ErrNotFound
	}
	if err := installUpdater(t.Context(), p.Service, 10*time.Second); err != nil {
		t.Fatalf("fallback: %v", err)
	}
	if !p.UpdaterEnabled() || len(p.calls) == 0 {
		t.Fatalf("fallback did not install updater: enabled=%v calls=%q", p.UpdaterEnabled(), p.calls)
	}

	// Non-ErrNotFound systemd-run error: returned directly without running inline fallback.
	_ = os.Remove(p.UnitPath(service.UpdateUnit))
	p.calls = nil
	startUpdaterInstall = func(context.Context, string) error {
		return errors.New("dbus failed")
	}
	if err := installUpdater(t.Context(), p.Service, 10*time.Second); err == nil || !strings.Contains(err.Error(), "dbus failed") {
		t.Fatalf("expected dbus error, got %v", err)
	}
	if len(p.calls) != 0 || p.UpdaterInstalled() {
		t.Fatalf("unexpected inline fallback on non-ErrNotFound error: calls=%q installed=%v", p.calls, p.UpdaterInstalled())
	}
}

// betweenAttempts is the log of an installUpdaterRetry. Its first line comes once the first attempt has ended, and before the wait for the next one, in the same
// goroutine: what do changes is complete when the next attempt starts, however slow the machine is.
type betweenAttempts struct {
	do  func()
	log bytes.Buffer
}

func (b *betweenAttempts) Write(line []byte) (int, error) {
	if do := b.do; do != nil {
		b.do = nil
		do()
	}
	return b.log.Write(line)
}

func TestInstallUpdaterRetry(t *testing.T) {
	origBackoff := retryBackoff
	t.Cleanup(func() { retryBackoff = origBackoff })

	t.Run("retries slow systemctl without holding lock during sleep", func(t *testing.T) {
		p := joined(t)
		_ = os.Remove(p.UnitPath(service.UpdateUnit))
		_ = os.Remove(p.Keeper())
		_ = os.Remove(p.LifeFile())

		retryBackoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
		var attempts atomic.Int32
		s := p.Service
		s.Systemctl = func(args ...string) error {
			if args[0] == "start" && args[1] == service.TrialUnit && attempts.Add(1) == 1 {
				return fmt.Errorf("systemctl start %s: %w", service.TrialUnit, context.DeadlineExceeded)
			}
			return nil
		}

		errs := &betweenAttempts{do: func() {
			unlock, err := p.Lock(t.Context(), 0)
			if err != nil {
				t.Errorf("lock was held between two attempts: %v", err)
				return
			}
			unlock()
		}}
		if err := installUpdaterRetry(t.Context(), errs, s); err != nil {
			t.Fatalf("installUpdaterRetry: %v\nlog:\n%s", err, errs.log.String())
		}
		if attempts.Load() != 2 || !p.UpdaterEnabled() {
			t.Errorf("attempts=%d enabled=%v", attempts.Load(), p.UpdaterEnabled())
		}
		logs := errs.log.String()
		if !strings.Contains(logs, "level=INFO") || strings.Contains(logs, "level=WARN") {
			t.Errorf("expected concise INFO retry log without WARN, got:\n%s", logs)
		}
	})

	t.Run("stops cleanly on ctx cancellation", func(t *testing.T) {
		p := joined(t)
		_ = os.Remove(p.UnitPath(service.UpdateUnit))
		retryBackoff = []time.Duration{10 * time.Second}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var attempts atomic.Int32
		s := p.Service
		s.Systemctl = func(args ...string) error {
			if args[0] == "start" {
				attempts.Add(1)
				time.AfterFunc(20*time.Millisecond, cancel)
				return errors.New("slow")
			}
			return nil
		}
		begin := time.Now()
		if err := installUpdaterRetry(ctx, io.Discard, s); err != nil {
			t.Fatalf("expected clean nil on cancel, got %v", err)
		}
		if attempts.Load() != 1 || time.Since(begin) > 2*time.Second {
			t.Errorf("attempts=%d took=%s", attempts.Load(), time.Since(begin))
		}
	})

	t.Run("stops cleanly when uninstalled during sleep without recreating UpdateDir", func(t *testing.T) {
		p := joined(t)
		_ = os.Remove(p.UnitPath(service.UpdateUnit))
		retryBackoff = []time.Duration{time.Millisecond, time.Millisecond}

		var attempts atomic.Int32
		s := p.Service
		s.Systemctl = func(args ...string) error {
			if args[0] == "start" && attempts.Add(1) == 1 {
				return errors.New("slow")
			}
			return nil
		}
		errs := &betweenAttempts{do: func() {
			// An uninstall takes the unit and, last, UpdateDir.
			if err := errors.Join(os.Remove(p.UnitPath(service.Unit)), os.RemoveAll(p.UpdateDir())); err != nil {
				t.Errorf("uninstall: %v", err)
			}
		}}
		if err := installUpdaterRetry(t.Context(), errs, s); err != nil {
			t.Fatalf("expected clean nil after uninstall, got %v", err)
		}
		if attempts.Load() != 1 {
			t.Errorf("ran %d attempts after uninstall", attempts.Load())
		}
		if _, err := os.Stat(p.UpdateDir()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("recreated UpdateDir after uninstall: %v", err)
		}
	})

	t.Run("stops cleanly when binary is replaced during sleep", func(t *testing.T) {
		p := joined(t)
		_ = os.Remove(p.UnitPath(service.UpdateUnit))
		retryBackoff = []time.Duration{time.Millisecond, time.Millisecond}

		var attempts atomic.Int32
		s := p.Service
		s.Systemctl = func(args ...string) error {
			if args[0] == "start" && attempts.Add(1) == 1 {
				return errors.New("slow")
			}
			return nil
		}
		errs := &betweenAttempts{do: func() {
			// Atomically replace s.Binary() with a new inode, as an upgrade does.
			tmp := p.Binary() + ".next"
			if err := errors.Join(os.WriteFile(tmp, []byte("newer-agent"), 0o755), os.Rename(tmp, p.Binary())); err != nil {
				t.Errorf("replace the binary: %v", err)
			}
		}}
		if err := installUpdaterRetry(t.Context(), errs, s); err != nil {
			t.Fatalf("expected clean nil after binary swap, got %v", err)
		}
		if attempts.Load() != 1 || p.UpdaterInstalled() {
			t.Errorf("attempts=%d installed=%v", attempts.Load(), p.UpdaterInstalled())
		}
	})

	t.Run("stops cleanly when updater is disabled or masked during sleep", func(t *testing.T) {
		for _, mode := range []string{"disabled", "masked"} {
			t.Run(mode, func(t *testing.T) {
				p := joined(t)
				if mode == "disabled" {
					// Updater installed and enabled, but broken so it needs repair.
					_ = os.WriteFile(p.Keeper(), []byte("broken"), 0o755)
				} else {
					// Updater missing altogether; person masks it during retry sleep.
					_ = os.Remove(p.UnitPath(service.UpdateUnit))
					_ = os.Remove(filepath.Join(p.Root, "etc/systemd/system/multi-user.target.wants", service.UpdateUnit))
				}
				retryBackoff = []time.Duration{time.Millisecond, time.Millisecond}

				var attempts atomic.Int32
				s := p.Service
				s.Systemctl = func(args ...string) error {
					if args[0] == "start" && attempts.Add(1) == 1 {
						return errors.New("slow")
					}
					return nil
				}
				errs := &betweenAttempts{do: func() {
					var err error
					if mode == "disabled" {
						err = os.Remove(filepath.Join(p.Root, "etc/systemd/system/multi-user.target.wants", service.UpdateUnit))
					} else {
						err = os.Symlink("/dev/null", p.UnitPath(service.UpdateUnit))
					}
					if err != nil {
						t.Errorf("%s: %v", mode, err)
					}
				}}
				if err := installUpdaterRetry(t.Context(), errs, s); err != nil {
					t.Fatalf("%s: expected clean nil, got %v", mode, err)
				}
				if attempts.Load() != 1 || p.UpdaterEnabled() {
					t.Errorf("%s: attempts=%d enabled=%v", mode, attempts.Load(), p.UpdaterEnabled())
				}
			})
		}
	})

	t.Run("returns error when retries are exhausted", func(t *testing.T) {
		p := joined(t)
		_ = os.Remove(p.UnitPath(service.UpdateUnit))
		retryBackoff = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}

		var attempts atomic.Int32
		s := p.Service
		s.Systemctl = func(args ...string) error {
			if args[0] == "start" {
				attempts.Add(1)
				return errors.New("still slow")
			}
			return nil
		}
		if err := installUpdaterRetry(t.Context(), io.Discard, s); err == nil {
			t.Fatal("expected error after exhausted retries")
		}
		if attempts.Load() != 3 {
			t.Errorf("attempts=%d, want 3", attempts.Load())
		}
	})

	t.Run("stops cleanly when state changes before taking lock", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(t *testing.T, p *place)
		}{
			{
				name: "binary replaced",
				mutate: func(t *testing.T, p *place) {
					tmp := p.Binary() + ".next"
					if err := errors.Join(os.WriteFile(tmp, []byte("newer-agent"), 0o755), os.Rename(tmp, p.Binary())); err != nil {
						t.Errorf("replace the binary: %v", err)
					}
				},
			},
			{
				name: "uninstalled",
				mutate: func(t *testing.T, p *place) {
					if err := os.Remove(p.UnitPath(service.Unit)); err != nil {
						t.Errorf("remove unit: %v", err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := joined(t)
				_ = os.Remove(p.UnitPath(service.UpdateUnit))
				p.calls = nil

				origLockRetry := lockRetry
				t.Cleanup(func() { lockRetry = origLockRetry })
				var lockCalls atomic.Int32
				lockRetry = func(ctx context.Context, s service.Service) (func(), error) {
					if lockCalls.Add(1) == 1 {
						tc.mutate(t, p)
					}
					return origLockRetry(ctx, s)
				}

				if err := installUpdaterRetry(t.Context(), io.Discard, p.Service); err != nil {
					t.Fatalf("expected clean nil after %s, got %v", tc.name, err)
				}
				if lockCalls.Load() != 1 {
					t.Errorf("lockCalls=%d, want 1", lockCalls.Load())
				}
				if len(p.calls) != 0 {
					t.Errorf("unexpected systemctl calls: %q", p.calls)
				}
				if p.UpdaterInstalled() {
					t.Errorf("updater unexpectedly installed")
				}
			})
		}
	})
}

// End-to-end subprocess test: with a slow systemctl that times out on the first attempt,
// `nodes-agent update --install` hands off immediately via `systemd-run --no-block --collect`
// (so the network start is not delayed) while the detached `--install --retry` process retries
// and installs & starts the updater without a new start of the network.
func TestSlowSystemctlInstallsUpdaterWithoutDelayingNetwork(t *testing.T) {
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	p := joined(t)
	for _, path := range []string{
		p.UnitPath(service.UpdateUnit),
		filepath.Join(p.Root, "etc/systemd/system/multi-user.target.wants", service.UpdateUnit),
		p.Keeper(),
		p.LifeFile(),
	} {
		_ = os.Remove(path)
	}

	bin := t.TempDir()
	state := t.TempDir()
	systemdRunArgs := filepath.Join(state, "systemd-run.args")
	systemctlLog := filepath.Join(state, "systemctl.log")
	slowMarker := filepath.Join(state, "slow.once")
	retryLog := filepath.Join(state, "retry.log")
	retryDone := filepath.Join(state, "retry.done")

	// Fake systemd-run: validates flags and spawns the command detached, returning immediately.
	systemdRunScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
has_no_block=0
has_collect=0
while [ "$#" -gt 0 ]; do
	case "$1" in
		--no-block) has_no_block=1; shift ;;
		--collect) has_collect=1; shift ;;
		-p) shift 2 ;;
		--*) shift ;;
		*) break ;;
	esac
done
if [ "$has_no_block" -ne 1 ] || [ "$has_collect" -ne 1 ]; then
	echo "missing --no-block or --collect" >&2
	exit 2
fi
( "$@" </dev/null >%q 2>&1; printf '%%s\n' "$?" > %q ) </dev/null >/dev/null 2>&1 &
exit 0
`, systemdRunArgs, retryLog, retryDone)
	if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(systemdRunScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Fake slow systemctl: hangs past the retry per-call timeout on the first trial start, then succeeds on retry.
	systemctlScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$1" = "start" ] && [ "$2" = %q ]; then
	if [ ! -e %q ]; then
		: > %q
		%s 5
		exit 0
	fi
fi
exit 0
`, systemctlLog, service.TrialUnit, slowMarker, slowMarker, sleepBin)
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(systemctlScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		atStart+"="+p.Root,
		atRetryTimeout+"=400ms",
		atRetryDelay+"=50ms",
		"PATH="+bin,
	)
	begin := time.Now()
	out, err := cmd.CombinedOutput()
	took := time.Since(begin)
	if err != nil {
		t.Fatalf("update --install failed after %s: %v\n%s", took, err, out)
	}
	// AC 2: `update --install` returns promptly without waiting for the slow systemctl.
	if took > 3*time.Second {
		t.Errorf("update --install delayed network start: took %s", took)
	}

	// Verify systemd-run was invoked with the expected transient unit properties.
	gotArgsRaw, err := os.ReadFile(systemdRunArgs)
	if err != nil {
		t.Fatalf("systemd-run was not invoked: %v", err)
	}
	selfPath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	selfHash, err := service.FileSHA256(selfPath)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(gotArgsRaw)), "\n")
	for _, want := range []string{
		"--quiet",
		"--no-block",
		"--collect",
		"--unit=" + service.UpdateInstallUnit,
		"--description=" + updaterInstallDescription(selfHash),
		"KillMode=mixed",
		"TimeoutStopSec=30",
		"Environment=GOMEMLIMIT=32MiB",
		"update",
		"--install",
		"--retry",
	} {
		if !slices.Contains(gotArgs, want) {
			t.Errorf("systemd-run args missing %q: %q", want, gotArgs)
		}
	}
	for _, arg := range gotArgs {
		if strings.Contains(arg, "PartOf=") {
			t.Errorf("systemd-run args must not set PartOf=: %q", gotArgs)
		}
	}

	// AC 1 & AC 3: Without restarting the network, wait for the detached retry process to succeed.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(retryDone); err == nil {
			if code := strings.TrimSpace(string(raw)); code != "0" {
				logs, _ := os.ReadFile(retryLog)
				t.Fatalf("detached retry exited %s\nlog:\n%s", code, logs)
			}
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := os.Stat(retryDone); err != nil {
		logs, _ := os.ReadFile(retryLog)
		ctl, _ := os.ReadFile(systemctlLog)
		t.Fatalf("detached retry did not finish in time\nretry log:\n%s\nsystemctl log:\n%s", logs, ctl)
	}

	if !p.UpdaterEnabled() {
		t.Error("updater is not installed and enabled after background retry")
	}
	if _, err := os.Stat(p.Keeper()); err != nil {
		t.Errorf("keeper missing after background retry: %v", err)
	}
	ctlLogRaw, _ := os.ReadFile(systemctlLog)
	ctlLog := string(ctlLogRaw)
	if strings.Count(ctlLog, "start "+service.TrialUnit) < 2 {
		t.Errorf("expected at least 2 trial start attempts (1 slow timeout + 1 retry), got:\n%s", ctlLog)
	}
	if !strings.Contains(ctlLog, "restart --no-block "+service.UpdateUnit) {
		t.Errorf("updater was never started, systemctl log:\n%s", ctlLog)
	}
	retryLogsRaw, _ := os.ReadFile(retryLog)
	retryLogs := string(retryLogsRaw)
	if !strings.Contains(retryLogs, "level=INFO") || strings.Contains(retryLogs, "level=WARN") {
		t.Errorf("expected INFO retry log without WARN, got:\n%s", retryLogs)
	}
}

func TestLaunchUpdaterInstallHandlesExistingAndFailedUnits(t *testing.T) {
	fakeProgram := func(t *testing.T, body string) (path, hash string) {
		t.Helper()
		path = filepath.Join(t.TempDir(), "nodes-agent")
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		hash, err := service.FileSHA256(path)
		if err != nil {
			t.Fatal(err)
		}
		return path, hash
	}

	// Repeated starts while nodes-agent-update-install.service is active, activating, or reloading for the SAME binary
	// succeed without stopping, resetting, restarting, or spawning extra helpers.
	for _, c := range []struct {
		state string
		exit  int
	}{
		{"active", 0},
		{"activating", 3},
		{"reloading", 0},
	} {
		t.Run("already_"+c.state+"_same_hash", func(t *testing.T) {
			program, hash := fakeProgram(t, "agent-v1")
			wantDesc := updaterInstallDescription(hash)
			bin, state := t.TempDir(), t.TempDir()
			runLog := filepath.Join(state, "systemd-run.log")
			ctlLog := filepath.Join(state, "systemctl.log")

			runScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
echo "Failed to start transient service unit: Unit %s was already loaded." >&2
exit 1
`, runLog, service.UpdateInstallUnit)
			ctlScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	printf '%%s\n' %q
	exit %d
fi
if [ "$1" = "show" ] && [ "$2" = "-p" ] && [ "$3" = "Description" ] && [ "$4" = "--value" ] && [ "$5" = %q ]; then
	printf '%%s\n' %q
	exit 0
fi
exit 1
`, ctlLog, service.UpdateInstallUnit, c.state, c.exit, service.UpdateInstallUnit, wantDesc)
			if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			if err := launchUpdaterInstall(t.Context(), program); err != nil {
				t.Fatalf("expected nil when unit is %s for same program, got %v", c.state, err)
			}
			runs, _ := os.ReadFile(runLog)
			if lines := strings.Split(strings.TrimSpace(string(runs)), "\n"); len(lines) != 1 {
				t.Errorf("expected 1 systemd-run call, got %d:\n%s", len(lines), runs)
			}
			ctls, _ := os.ReadFile(ctlLog)
			wantCtls := "is-active " + service.UpdateInstallUnit + "\nshow -p Description --value " + service.UpdateInstallUnit
			if got := strings.TrimSpace(string(ctls)); got != wantCtls {
				t.Errorf("systemctl calls = %q, want %q", got, wantCtls)
			}
		})
	}

	// Active helper belonging to an older/different binary (or legacy/empty Description) is stopped, reset,
	// and replaced with a new helper tagged with the current binary's SHA-256.
	_, oldHash := fakeProgram(t, "agent-old-bad")
	for _, c := range []struct {
		name    string
		state   string
		exit    int
		oldDesc string
	}{
		{"different_hash_active", "active", 0, updaterInstallDescription(oldHash)},
		{"different_hash_activating", "activating", 3, updaterInstallDescription(oldHash)},
		{"different_hash_reloading", "reloading", 0, updaterInstallDescription(oldHash)},
		{"legacy_description", "active", 0, "Install the updater of the qits nodes agent"},
		{"empty_description", "active", 0, ""},
	} {
		t.Run("stale_helper_"+c.name, func(t *testing.T) {
			program, newHash := fakeProgram(t, "agent-new-good")
			wantDesc := updaterInstallDescription(newHash)
			bin, state := t.TempDir(), t.TempDir()
			runLog := filepath.Join(state, "systemd-run.log")
			ctlLog := filepath.Join(state, "systemctl.log")
			unitState := filepath.Join(state, "unit.state")
			unitDesc := filepath.Join(state, "unit.desc")
			if err := os.WriteFile(unitState, []byte(c.state+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unitDesc, []byte(c.oldDesc+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			runScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
desc=""
for arg in "$@"; do
	case "$arg" in
		--description=*) desc="${arg#--description=}" ;;
	esac
done
read cur < %q 2>/dev/null || cur="inactive"
if [ "$cur" != "inactive" ]; then
	echo "Failed to start transient service unit: Unit %s was already loaded." >&2
	exit 1
fi
printf 'active\n' > %q
printf '%%s\n' "$desc" > %q
exit 0
`, runLog, unitState, service.UpdateInstallUnit, unitState, unitDesc)
			ctlScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
read cur < %q 2>/dev/null || cur="inactive"
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	printf '%%s\n' "$cur"
	[ "$cur" = "active" ] && exit 0
	exit %d
fi
if [ "$1" = "show" ] && [ "$2" = "-p" ] && [ "$3" = "Description" ] && [ "$4" = "--value" ] && [ "$5" = %q ]; then
	IFS= read -r desc < %q 2>/dev/null || desc=""
	printf '%%s\n' "$desc"
	exit 0
fi
if [ "$1" = "stop" ] && [ "$2" = %q ]; then
	printf 'inactive\n' > %q
	printf '\n' > %q
	exit 0
fi
if [ "$1" = "reset-failed" ] && [ "$2" = %q ]; then
	exit 0
fi
exit 1
`, ctlLog, unitState, service.UpdateInstallUnit, c.exit, service.UpdateInstallUnit, unitDesc, service.UpdateInstallUnit, unitState, unitDesc, service.UpdateInstallUnit)
			if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			if err := launchUpdaterInstall(t.Context(), program); err != nil {
				t.Fatalf("expected stale helper replacement to succeed, got %v", err)
			}
			runs, _ := os.ReadFile(runLog)
			lines := strings.Split(strings.TrimSpace(string(runs)), "\n")
			if len(lines) != 2 {
				t.Fatalf("expected 2 systemd-run calls (initial + replacement), got %d:\n%s", len(lines), runs)
			}
			if !strings.Contains(lines[1], "--description="+wantDesc) {
				t.Errorf("replacement systemd-run call missing new description %q:\n%s", wantDesc, lines[1])
			}
			if gotDesc, _ := os.ReadFile(unitDesc); strings.TrimSpace(string(gotDesc)) != wantDesc {
				t.Errorf("running unit description = %q, want %q", strings.TrimSpace(string(gotDesc)), wantDesc)
			}
			ctls, _ := os.ReadFile(ctlLog)
			wantCtls := strings.Join([]string{
				"is-active " + service.UpdateInstallUnit,
				"show -p Description --value " + service.UpdateInstallUnit,
				"stop " + service.UpdateInstallUnit,
				"reset-failed " + service.UpdateInstallUnit,
			}, "\n")
			if got := strings.TrimSpace(string(ctls)); got != wantCtls {
				t.Errorf("systemctl calls =\n%s\nwant:\n%s", got, wantCtls)
			}
		})
	}

	// Concurrent safety: if replacing a stale helper loses a race to another start of the SAME binary,
	// the retry sees an active unit with the matching description and returns nil.
	t.Run("stale_helper_retry_concurrent_same_hash_succeeds", func(t *testing.T) {
		program, newHash := fakeProgram(t, "agent-new-good")
		wantDesc := updaterInstallDescription(newHash)
		bin, state := t.TempDir(), t.TempDir()
		unitDesc := filepath.Join(state, "unit.desc")
		if err := os.WriteFile(unitDesc, []byte(updaterInstallDescription(oldHash)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		runScript := fmt.Sprintf(`#!/bin/sh
echo "Failed to start transient service unit: Unit %s was already loaded." >&2
exit 1
`, service.UpdateInstallUnit)
		ctlScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	echo "active"
	exit 0
fi
if [ "$1" = "show" ] && [ "$2" = "-p" ] && [ "$3" = "Description" ] && [ "$4" = "--value" ] && [ "$5" = %q ]; then
	IFS= read -r desc < %q 2>/dev/null || desc=""
	printf '%%s\n' "$desc"
	exit 0
fi
if [ "$1" = "stop" ] && [ "$2" = %q ]; then
	# Simulate a concurrent start of the same new binary winning immediately after stop.
	printf '%%s\n' %q > %q
	exit 0
fi
exit 0
`, service.UpdateInstallUnit, service.UpdateInstallUnit, unitDesc, service.UpdateInstallUnit, wantDesc, unitDesc)
		if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)

		if err := launchUpdaterInstall(t.Context(), program); err != nil {
			t.Fatalf("expected nil when concurrent same-hash helper won race, got %v", err)
		}
	})

	// A unit stuck in failed state is cleared with reset-failed and systemd-run succeeds on retry.
	t.Run("failed_unit_is_reset_and_retried", func(t *testing.T) {
		program, _ := fakeProgram(t, "agent-v1")
		bin, state := t.TempDir(), t.TempDir()
		runLog := filepath.Join(state, "systemd-run.log")
		ctlLog := filepath.Join(state, "systemctl.log")
		unitState := filepath.Join(state, "unit.state")
		if err := os.WriteFile(unitState, []byte("failed\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		runScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
read cur < %q 2>/dev/null || cur=""
if [ "$cur" = "failed" ]; then
	echo "Failed to start transient service unit: Unit %s was already loaded." >&2
	exit 1
fi
printf 'active\n' > %q
exit 0
`, runLog, unitState, service.UpdateInstallUnit, unitState)
		ctlScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
read cur < %q 2>/dev/null || cur="inactive"
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	printf '%%s\n' "$cur"
	[ "$cur" = "active" ] && exit 0
	exit 3
fi
if [ "$1" = "reset-failed" ] && [ "$2" = %q ]; then
	printf 'inactive\n' > %q
	exit 0
fi
exit 1
`, ctlLog, unitState, service.UpdateInstallUnit, service.UpdateInstallUnit, unitState)
		if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)

		if err := launchUpdaterInstall(t.Context(), program); err != nil {
			t.Fatalf("expected recovery from failed state, got %v", err)
		}
		runs, _ := os.ReadFile(runLog)
		if lines := strings.Split(strings.TrimSpace(string(runs)), "\n"); len(lines) != 2 {
			t.Errorf("expected 2 systemd-run calls (initial + retry), got %d:\n%s", len(lines), runs)
		}
		ctls, _ := os.ReadFile(ctlLog)
		wantCtls := "is-active " + service.UpdateInstallUnit + "\nreset-failed " + service.UpdateInstallUnit
		if got := strings.TrimSpace(string(ctls)); got != wantCtls {
			t.Errorf("systemctl calls = %q, want %q", got, wantCtls)
		}
	})

	// An unrelated systemd-run failure (unit inactive) returns an error after one retry.
	t.Run("unrelated_error_returns_error", func(t *testing.T) {
		program, _ := fakeProgram(t, "agent-v1")
		bin, state := t.TempDir(), t.TempDir()
		runLog := filepath.Join(state, "systemd-run.log")

		runScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
echo "Failed to connect to bus" >&2
exit 1
`, runLog)
		ctlScript := `#!/bin/sh
if [ "$1" = "is-active" ]; then
	echo "inactive"
	exit 3
fi
exit 1
`
		if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)

		err := launchUpdaterInstall(t.Context(), program)
		if err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") {
			t.Fatalf("expected bus error, got %v", err)
		}
		runs, _ := os.ReadFile(runLog)
		if lines := strings.Split(strings.TrimSpace(string(runs)), "\n"); len(lines) != 2 {
			t.Errorf("expected 2 systemd-run calls, got %d:\n%s", len(lines), runs)
		}
	})

	// Crash-loop simulation: repeated `update --install` invocations while the helper is sleeping in retry backoff
	// never interrupt it and never pile up extra helper processes; the single helper finishes installing the updater.
	t.Run("crash_loop_restarts_do_not_interrupt_or_pile_up_helpers", func(t *testing.T) {
		sleepBin, err := exec.LookPath("sleep")
		if err != nil {
			t.Fatal(err)
		}
		p := joined(t)
		for _, path := range []string{
			p.UnitPath(service.UpdateUnit),
			filepath.Join(p.Root, "etc/systemd/system/multi-user.target.wants", service.UpdateUnit),
			p.Keeper(),
			p.LifeFile(),
		} {
			_ = os.Remove(path)
		}

		bin, state := t.TempDir(), t.TempDir()
		unitState := filepath.Join(state, "unit.state")
		unitDesc := filepath.Join(state, "unit.desc")
		spawnCount := filepath.Join(state, "spawn.log")
		releaseGate := filepath.Join(state, "release.gate")
		retryLog := filepath.Join(state, "retry.log")
		retryDone := filepath.Join(state, "retry.done")

		systemdRunScript := fmt.Sprintf(`#!/bin/sh
desc=""
while [ "$#" -gt 0 ]; do
	case "$1" in
		-p) shift 2 ;;
		--description=*) desc="${1#--description=}"; shift ;;
		--*) shift ;;
		*) break ;;
	esac
done
read cur < %q 2>/dev/null || cur=""
if [ "$cur" = "active" ]; then
	echo "Unit %s already exists." >&2
	exit 1
fi
printf 'active\n' > %q
printf '%%s\n' "$desc" > %q
printf 'spawn\n' >> %q
( "$@" </dev/null >%q 2>&1; code=$?; printf 'inactive\n' > %q; printf '%%s\n' "$code" > %q ) </dev/null >/dev/null 2>&1 &
exit 0
`, unitState, service.UpdateInstallUnit, unitState, unitDesc, spawnCount, retryLog, unitState, retryDone)
		systemctlScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	read cur < %q 2>/dev/null || cur="inactive"
	printf '%%s\n' "$cur"
	[ "$cur" = "active" ] && exit 0
	exit 3
fi
if [ "$1" = "show" ] && [ "$2" = "-p" ] && [ "$3" = "Description" ] && [ "$4" = "--value" ] && [ "$5" = %q ]; then
	IFS= read -r desc < %q 2>/dev/null || desc=""
	printf '%%s\n' "$desc"
	exit 0
fi
if [ "$1" = "start" ] && [ "$2" = %q ]; then
	if [ ! -e %q ]; then
		%s 5
		exit 0
	fi
fi
exit 0
`, service.UpdateInstallUnit, unitState, service.UpdateInstallUnit, unitDesc, service.TrialUnit, releaseGate, sleepBin)
		if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(systemdRunScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(systemctlScript), 0o755); err != nil {
			t.Fatal(err)
		}

		env := append(os.Environ(),
			atStart+"="+p.Root,
			atRetryTimeout+"=200ms",
			atRetryDelay+"=1500ms",
			"PATH="+bin,
		)
		// Fire 5 back-to-back `update --install` invocations (simulating rapid crash-loop restarts while helper runs/sleeps).
		for i := range 5 {
			cmd := exec.Command(os.Args[0])
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("start #%d failed: %v\n%s", i+1, err, out)
			}
			time.Sleep(50 * time.Millisecond)
		}
		// Release the slow trial gate so the single running helper completes on its next retry.
		if err := os.WriteFile(releaseGate, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(retryDone); err == nil {
				if code := strings.TrimSpace(string(raw)); code != "0" {
					logs, _ := os.ReadFile(retryLog)
					t.Fatalf("helper exited %s\nlog:\n%s", code, logs)
				}
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if _, err := os.Stat(retryDone); err != nil {
			logs, _ := os.ReadFile(retryLog)
			t.Fatalf("helper did not finish in time\nlog:\n%s", logs)
		}
		spawns, _ := os.ReadFile(spawnCount)
		if n := len(strings.Split(strings.TrimSpace(string(spawns)), "\n")); n != 1 {
			t.Errorf("expected exactly 1 helper spawn across 5 crash-loop starts, got %d", n)
		}
		if !p.UpdaterEnabled() {
			t.Error("updater was not installed and enabled after crash-loop starts")
		}
	})
}

func TestInstallUpdaterErrBusy(t *testing.T) {
	selfPath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	selfHash, err := service.FileSHA256(selfPath)
	if err != nil {
		t.Fatal(err)
	}
	wantDesc := updaterInstallDescription(selfHash)
	oldHash := strings.Repeat("a", 64)
	if oldHash == selfHash {
		oldHash = strings.Repeat("b", 64)
	}

	// Case 1 (crash-loop-fails-in): ErrBusy + active helper with different/legacy/empty description
	// skips the redundant systemd-run/is-active/show and goes straight to stop, reset-failed, and systemd-run (5 calls total).
	for _, c := range []struct {
		name    string
		state   string
		exit    int
		oldDesc string
	}{
		{"different_hash_active", "active", 0, updaterInstallDescription(oldHash)},
		{"different_hash_activating", "activating", 3, updaterInstallDescription(oldHash)},
		{"different_hash_reloading", "reloading", 0, updaterInstallDescription(oldHash)},
		{"legacy_description", "active", 0, "Install the updater of the qits nodes agent"},
		{"empty_description", "active", 0, ""},
	} {
		t.Run("stale_helper_"+c.name, func(t *testing.T) {
			p := newPlace(t)
			s := service.Service{Root: p.Root}
			unlock, err := s.Lock(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()

			bin, state := t.TempDir(), t.TempDir()
			callsLog := filepath.Join(state, "calls.log")
			runLog := filepath.Join(state, "systemd-run.log")
			ctlLog := filepath.Join(state, "systemctl.log")
			unitState := filepath.Join(state, "unit.state")
			unitDesc := filepath.Join(state, "unit.desc")
			if err := os.WriteFile(unitState, []byte(c.state+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unitDesc, []byte(c.oldDesc+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			runScript := fmt.Sprintf(`#!/bin/sh
printf 'systemd-run %%s\n' "$*" >> %q
printf '%%s\n' "$*" >> %q
desc=""
for arg in "$@"; do
	case "$arg" in
		--description=*) desc="${arg#--description=}" ;;
	esac
done
read cur < %q 2>/dev/null || cur="inactive"
if [ "$cur" != "inactive" ]; then
	echo "Failed to start transient service unit: Unit %s was already loaded." >&2
	exit 1
fi
printf 'active\n' > %q
printf '%%s\n' "$desc" > %q
exit 0
`, callsLog, runLog, unitState, service.UpdateInstallUnit, unitState, unitDesc)
			ctlScript := fmt.Sprintf(`#!/bin/sh
printf 'systemctl %%s\n' "$*" >> %q
printf '%%s\n' "$*" >> %q
read cur < %q 2>/dev/null || cur="inactive"
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	printf '%%s\n' "$cur"
	[ "$cur" = "active" ] && exit 0
	exit %d
fi
if [ "$1" = "show" ] && [ "$2" = "-p" ] && [ "$3" = "Description" ] && [ "$4" = "--value" ] && [ "$5" = %q ]; then
	IFS= read -r desc < %q 2>/dev/null || desc=""
	printf '%%s\n' "$desc"
	exit 0
fi
if [ "$1" = "stop" ] && [ "$2" = %q ]; then
	printf 'inactive\n' > %q
	printf '\n' > %q
	exit 0
fi
if [ "$1" = "reset-failed" ] && [ "$2" = %q ]; then
	exit 0
fi
exit 1
`, callsLog, ctlLog, unitState, service.UpdateInstallUnit, c.exit, service.UpdateInstallUnit, unitDesc, service.UpdateInstallUnit, unitState, unitDesc, service.UpdateInstallUnit)
			if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			if err := installUpdater(t.Context(), s, 10*time.Second); err != nil {
				t.Fatalf("expected stale helper replacement under ErrBusy to succeed, got %v", err)
			}
			runs, _ := os.ReadFile(runLog)
			lines := strings.Split(strings.TrimSpace(string(runs)), "\n")
			if len(lines) != 1 {
				t.Fatalf("expected 1 systemd-run call (no doomed initial attempt), got %d:\n%s", len(lines), runs)
			}
			if !strings.Contains(lines[0], "--description="+wantDesc) {
				t.Errorf("replacement systemd-run call missing new description %q:\n%s", wantDesc, lines[0])
			}
			if gotDesc, _ := os.ReadFile(unitDesc); strings.TrimSpace(string(gotDesc)) != wantDesc {
				t.Errorf("running unit description = %q, want %q", strings.TrimSpace(string(gotDesc)), wantDesc)
			}
			ctls, _ := os.ReadFile(ctlLog)
			wantCtls := strings.Join([]string{
				"is-active " + service.UpdateInstallUnit,
				"show -p Description --value " + service.UpdateInstallUnit,
				"stop " + service.UpdateInstallUnit,
				"reset-failed " + service.UpdateInstallUnit,
			}, "\n")
			if got := strings.TrimSpace(string(ctls)); got != wantCtls {
				t.Errorf("systemctl calls =\n%s\nwant:\n%s", got, wantCtls)
			}
			callsRaw, _ := os.ReadFile(callsLog)
			calls := strings.Split(strings.TrimSpace(string(callsRaw)), "\n")
			if len(calls) != 5 {
				t.Fatalf("expected exactly 5 calls (is-active, show, stop, reset-failed, systemd-run), got %d:\n%s", len(calls), callsRaw)
			}
			wantPrefix := []string{
				"systemctl is-active " + service.UpdateInstallUnit,
				"systemctl show -p Description --value " + service.UpdateInstallUnit,
				"systemctl stop " + service.UpdateInstallUnit,
				"systemctl reset-failed " + service.UpdateInstallUnit,
			}
			if !slices.Equal(calls[:4], wantPrefix) || !strings.HasPrefix(calls[4], "systemd-run ") {
				t.Errorf("call sequence =\n%s\nwant %q followed by systemd-run", callsRaw, wantPrefix)
			}
		})
	}

	// Concurrent safety under ErrBusy: if another start of the same new binary wins the race right after stop,
	// systemd-run fails and the matching-description check succeeds with nil.
	t.Run("stale_helper_concurrent_same_hash_succeeds", func(t *testing.T) {
		p := newPlace(t)
		s := service.Service{Root: p.Root}
		unlock, err := s.Lock(t.Context(), 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()

		bin, state := t.TempDir(), t.TempDir()
		unitDesc := filepath.Join(state, "unit.desc")
		if err := os.WriteFile(unitDesc, []byte(updaterInstallDescription(oldHash)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runScript := fmt.Sprintf(`#!/bin/sh
echo "Failed to start transient service unit: Unit %s was already loaded." >&2
exit 1
`, service.UpdateInstallUnit)
		ctlScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	echo "active"
	exit 0
fi
if [ "$1" = "show" ] && [ "$2" = "-p" ] && [ "$3" = "Description" ] && [ "$4" = "--value" ] && [ "$5" = %q ]; then
	IFS= read -r desc < %q 2>/dev/null || desc=""
	printf '%%s\n' "$desc"
	exit 0
fi
if [ "$1" = "stop" ] && [ "$2" = %q ]; then
	printf '%%s\n' %q > %q
	exit 0
fi
exit 0
`, service.UpdateInstallUnit, service.UpdateInstallUnit, unitDesc, service.UpdateInstallUnit, wantDesc, unitDesc)
		if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)

		if err := installUpdater(t.Context(), s, 10*time.Second); err != nil {
			t.Fatalf("expected nil when concurrent same-hash helper won race under ErrBusy, got %v", err)
		}
	})

	// Case 2 (retry-update): ErrBusy + active helper with SAME hash returns nil without calling launch or stopping it.
	for _, c := range []struct {
		state string
		exit  int
	}{
		{"active", 0},
		{"activating", 3},
		{"reloading", 0},
	} {
		t.Run("same_hash_"+c.state, func(t *testing.T) {
			p := newPlace(t)
			s := service.Service{Root: p.Root}
			unlock, err := s.Lock(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()

			bin, state := t.TempDir(), t.TempDir()
			runLog := filepath.Join(state, "systemd-run.log")
			ctlLog := filepath.Join(state, "systemctl.log")
			runScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nexit 1\n", runLog)
			ctlScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	printf '%%s\n' %q
	exit %d
fi
if [ "$1" = "show" ] && [ "$2" = "-p" ] && [ "$3" = "Description" ] && [ "$4" = "--value" ] && [ "$5" = %q ]; then
	printf '%%s\n' %q
	exit 0
fi
exit 1
`, ctlLog, service.UpdateInstallUnit, c.state, c.exit, service.UpdateInstallUnit, wantDesc)
			if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			if err := installUpdater(t.Context(), s, 10*time.Second); err != nil {
				t.Fatalf("expected nil for same-hash helper (%s), got %v", c.state, err)
			}
			if runs, _ := os.ReadFile(runLog); len(runs) != 0 {
				t.Errorf("unexpected systemd-run calls for same-hash helper:\n%s", runs)
			}
			ctls, _ := os.ReadFile(ctlLog)
			wantCtls := "is-active " + service.UpdateInstallUnit + "\nshow -p Description --value " + service.UpdateInstallUnit
			if got := strings.TrimSpace(string(ctls)); got != wantCtls {
				t.Errorf("systemctl calls = %q, want %q", got, wantCtls)
			}
		})
	}

	// Case 3 (uninstall-loop): ErrBusy + inactive/failed/deactivating helper returns nil without launching.
	for _, stateName := range []string{"inactive", "failed", "deactivating"} {
		t.Run("helper_"+stateName, func(t *testing.T) {
			p := newPlace(t)
			s := service.Service{Root: p.Root}
			unlock, err := s.Lock(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()

			bin, state := t.TempDir(), t.TempDir()
			runLog := filepath.Join(state, "systemd-run.log")
			ctlLog := filepath.Join(state, "systemctl.log")
			runScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nexit 1\n", runLog)
			ctlScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	printf '%%s\n' %q
	exit 3
fi
exit 1
`, ctlLog, service.UpdateInstallUnit, stateName)
			if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			if err := installUpdater(t.Context(), s, 10*time.Second); err != nil {
				t.Fatalf("expected nil when helper is %s, got %v", stateName, err)
			}
			if runs, _ := os.ReadFile(runLog); len(runs) != 0 {
				t.Errorf("unexpected systemd-run calls when helper is %s:\n%s", stateName, runs)
			}
			ctls, _ := os.ReadFile(ctlLog)
			if got := strings.TrimSpace(string(ctls)); got != "is-active "+service.UpdateInstallUnit {
				t.Errorf("systemctl calls = %q, want only is-active", got)
			}
		})
	}

	// Case 4: ErrBusy + systemctl errors or timeouts return nil promptly without blocking network startup.
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		ctlScript string
	}{
		{
			name:      "is_active_error",
			ctlScript: "#!/bin/sh\necho 'System has not been booted with systemd' >&2\nexit 1\n",
		},
		{
			name: "show_error",
			ctlScript: fmt.Sprintf(`#!/bin/sh
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	echo "active"
	exit 0
fi
echo "Failed to connect to bus" >&2
exit 1
`, service.UpdateInstallUnit),
		},
		{
			name:      "is_active_timeout",
			ctlScript: "#!/bin/sh\nexec " + sleepBin + " 60\n",
		},
		{
			name: "show_timeout",
			ctlScript: fmt.Sprintf(`#!/bin/sh
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	echo "active"
	exit 0
fi
exec %s 60
`, service.UpdateInstallUnit, sleepBin),
		},
	} {
		t.Run("systemctl_"+c.name, func(t *testing.T) {
			origTimeout := installLaunchTimeout
			installLaunchTimeout = 250 * time.Millisecond
			t.Cleanup(func() { installLaunchTimeout = origTimeout })

			p := newPlace(t)
			s := service.Service{Root: p.Root}
			unlock, err := s.Lock(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()

			bin, state := t.TempDir(), t.TempDir()
			runLog := filepath.Join(state, "systemd-run.log")
			runScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nexit 1\n", runLog)
			if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(c.ctlScript), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			begin := time.Now()
			if err := installUpdater(t.Context(), s, 10*time.Second); err != nil {
				t.Fatalf("%s: expected nil, got %v", c.name, err)
			}
			if took := time.Since(begin); took > 2*time.Second {
				t.Errorf("%s: blocked network startup for %s", c.name, took)
			}
			if runs, _ := os.ReadFile(runLog); len(runs) != 0 {
				t.Errorf("%s: unexpected systemd-run calls:\n%s", c.name, runs)
			}
		})
	}
}

// expiring is a context whose deadline passes when the test calls expire, not when a clock says so. context.WithTimeout asks a parent for its Deadline once,
// so budgets is the number of time budgets that were made from it.
type expiring struct {
	context.Context
	done    chan struct{}
	budgets atomic.Int32
}

func newExpiring(ctx context.Context) *expiring {
	return &expiring{Context: ctx, done: make(chan struct{})}
}

func (e *expiring) expire() { close(e.done) }

func (e *expiring) Done() <-chan struct{} { return e.done }

func (e *expiring) Err() error {
	select {
	case <-e.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (e *expiring) Deadline() (time.Time, bool) {
	e.budgets.Add(1)
	return time.Time{}, false
}

// The deadline passes while systemctl stop hangs: the launch ends there and does nothing more. The check for an old helper (is-active and show) and its
// replacement (stop, reset-failed and systemd-run) share one budget. No clock decides here: the deadline passes once stop has begun, and stop ends only when it
// is killed. In the bubble of synctest the time stands still while the launch waits for a process, so a time limit of its own never ends stop either. A launch
// that does not end stop at the deadline hangs, and hung makes a failure of that.
func TestInstallUpdaterSlowStopDoesNotDelayNetwork(t *testing.T) {
	const hung = time.Minute
	oldDesc := updaterInstallDescription(strings.Repeat("c", 64))

	for _, holdLock := range []bool{false, true} {
		name := "lock_free"
		if holdLock {
			name = "lock_held"
		}
		t.Run(name, func(t *testing.T) {
			p := newPlace(t)
			s := service.Service{Root: p.Root}
			if holdLock {
				unlock, err := s.Lock(t.Context(), 0)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			}

			bin, state := t.TempDir(), t.TempDir()
			callLog := filepath.Join(state, "calls.log")
			// stop writes a line to begun, and then waits for one from held.
			fifo := func(name string) *os.File {
				path := filepath.Join(state, name)
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
				f, err := os.OpenFile(path, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { f.Close() })
				return f
			}
			begun, held := fifo("begun"), fifo("held")
			runScript := fmt.Sprintf(`#!/bin/sh
echo systemd-run >> %q
echo "Failed to start transient service unit: Unit %s was already loaded." >&2
exit 1
`, callLog, service.UpdateInstallUnit)
			ctlScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	echo "active"
	exit 0
fi
if [ "$1" = "show" ] && [ "$2" = "-p" ] && [ "$3" = "Description" ] && [ "$4" = "--value" ] && [ "$5" = %q ]; then
	printf '%%s\n' %q
	exit 0
fi
if [ "$1" = "stop" ] && [ "$2" = %q ]; then
	echo >> %q
	read line < %q
	exit 0
fi
exit 1
`, callLog, service.UpdateInstallUnit, service.UpdateInstallUnit, oldDesc, service.UpdateInstallUnit, begun.Name(), held.Name())
			if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			calls := func() string {
				raw, _ := os.ReadFile(callLog)
				return string(raw)
			}
			// Made outside the bubble, so this one runs on the real clock.
			tooLong := make(chan struct{})
			defer time.AfterFunc(hung, func() { close(tooLong) }).Stop()

			synctest.Test(t, func(t *testing.T) {
				ctx := newExpiring(t.Context())
				ended := make(chan error, 1)
				go func() {
					ended <- installUpdaterOnce(ctx, time.Now().Add(time.Hour), time.Hour, s, nil)
					begun.Close()
				}()
				if _, err := begun.Read(make([]byte, 1)); err != nil {
					t.Fatalf("the launch ended before systemctl stop: %v\n%s", <-ended, calls())
				}
				expired := time.Now()
				ctx.expire()

				var err error
				select {
				case err = <-ended:
				case <-tooLong:
					t.Error("systemctl stop delays the network start: it goes on after the deadline of the launch")
					if _, err := held.WriteString("\n"); err != nil {
						t.Error(err)
					}
					err = <-ended
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("expected deadline error from slow systemctl stop, got %v", err)
				}
				if took := time.Since(expired); took != 0 {
					t.Errorf("the launch waited %s after its deadline", took)
				}
				if n := ctx.budgets.Load(); n != 1 {
					t.Errorf("the launch made %d time budgets, want one for all its calls", n)
				}
			})
			if s.UpdaterInstalled() {
				t.Error("unexpected inline fallback installation on slow stop")
			}
			if !strings.HasSuffix(calls(), "stop "+service.UpdateInstallUnit+"\n") {
				t.Errorf("the launch went on after its deadline:\n%s", calls())
			}
		})
	}
}

// With a slow systemctl/systemd-run (~1.1s per call) and a stale helper active, the raised 15s installLaunchTimeout
// and skipped redundant ErrBusy checks allow the full replacement sequence to finish cleanly inside the 20s starting budget.
func TestInstallUpdaterSlowSystemctlReplacesStaleHelper(t *testing.T) {
	if installLaunchTimeout != 15*time.Second {
		t.Fatalf("installLaunchTimeout = %s, want 15s", installLaunchTimeout)
	}
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	selfPath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	selfHash, err := service.FileSHA256(selfPath)
	if err != nil {
		t.Fatal(err)
	}
	wantDesc := updaterInstallDescription(selfHash)
	oldHash := strings.Repeat("d", 64)
	if oldHash == selfHash {
		oldHash = strings.Repeat("e", 64)
	}
	oldDesc := updaterInstallDescription(oldHash)

	for _, c := range []struct {
		name      string
		holdLock  bool
		wantCalls int
	}{
		{"lock_held", true, 5},
		{"lock_free", false, 6},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPlace(t)
			s := service.Service{Root: p.Root}
			if c.holdLock {
				unlock, err := s.Lock(t.Context(), 0)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			}

			bin, state := t.TempDir(), t.TempDir()
			callsLog := filepath.Join(state, "calls.log")
			unitState := filepath.Join(state, "unit.state")
			unitDesc := filepath.Join(state, "unit.desc")
			if err := os.WriteFile(unitState, []byte("active\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unitDesc, []byte(oldDesc+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			runScript := fmt.Sprintf(`#!/bin/sh
printf 'systemd-run %%s\n' "$*" >> %q
%s 1.1
desc=""
for arg in "$@"; do
	case "$arg" in
		--description=*) desc="${arg#--description=}" ;;
	esac
done
read cur < %q 2>/dev/null || cur="inactive"
if [ "$cur" != "inactive" ]; then
	echo "Failed to start transient service unit: Unit %s was already loaded." >&2
	exit 1
fi
printf 'active\n' > %q
printf '%%s\n' "$desc" > %q
exit 0
`, callsLog, sleepBin, unitState, service.UpdateInstallUnit, unitState, unitDesc)
			ctlScript := fmt.Sprintf(`#!/bin/sh
printf 'systemctl %%s\n' "$*" >> %q
%s 1.1
read cur < %q 2>/dev/null || cur="inactive"
if [ "$1" = "is-active" ] && [ "$2" = %q ]; then
	printf '%%s\n' "$cur"
	[ "$cur" = "active" ] && exit 0
	exit 3
fi
if [ "$1" = "show" ] && [ "$2" = "-p" ] && [ "$3" = "Description" ] && [ "$4" = "--value" ] && [ "$5" = %q ]; then
	IFS= read -r desc < %q 2>/dev/null || desc=""
	printf '%%s\n' "$desc"
	exit 0
fi
if [ "$1" = "stop" ] && [ "$2" = %q ]; then
	printf 'inactive\n' > %q
	printf '\n' > %q
	exit 0
fi
if [ "$1" = "reset-failed" ] && [ "$2" = %q ]; then
	exit 0
fi
exit 1
`, callsLog, sleepBin, unitState, service.UpdateInstallUnit, service.UpdateInstallUnit, unitDesc, service.UpdateInstallUnit, unitState, unitDesc, service.UpdateInstallUnit)
			if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(runScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(ctlScript), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			begin := time.Now()
			if err := installUpdater(t.Context(), s, starting); err != nil {
				t.Fatalf("expected slow stale-helper replacement to succeed within %s, got %v (after %s)", installLaunchTimeout, err, time.Since(begin))
			}
			took := time.Since(begin)
			if took < 5*time.Second || took >= starting {
				t.Errorf("took %s, want >= 5s (proving > old 5s timeout) and < %s", took, starting)
			}
			if gotState, _ := os.ReadFile(unitState); strings.TrimSpace(string(gotState)) != "active" {
				t.Errorf("final unit state = %q, want active", strings.TrimSpace(string(gotState)))
			}
			if gotDesc, _ := os.ReadFile(unitDesc); strings.TrimSpace(string(gotDesc)) != wantDesc {
				t.Errorf("final unit description = %q, want %q", strings.TrimSpace(string(gotDesc)), wantDesc)
			}
			callsRaw, _ := os.ReadFile(callsLog)
			calls := strings.Split(strings.TrimSpace(string(callsRaw)), "\n")
			if len(calls) != c.wantCalls {
				t.Fatalf("expected %d calls, got %d:\n%s", c.wantCalls, len(calls), callsRaw)
			}
			if c.holdLock {
				wantPrefix := []string{
					"systemctl is-active " + service.UpdateInstallUnit,
					"systemctl show -p Description --value " + service.UpdateInstallUnit,
					"systemctl stop " + service.UpdateInstallUnit,
					"systemctl reset-failed " + service.UpdateInstallUnit,
				}
				if !slices.Equal(calls[:4], wantPrefix) || !strings.HasPrefix(calls[4], "systemd-run ") || !strings.Contains(calls[4], "--description="+wantDesc) {
					t.Errorf("unexpected call sequence for lock_held:\n%s", callsRaw)
				}
			} else {
				wantMid := []string{
					"systemctl is-active " + service.UpdateInstallUnit,
					"systemctl show -p Description --value " + service.UpdateInstallUnit,
					"systemctl stop " + service.UpdateInstallUnit,
					"systemctl reset-failed " + service.UpdateInstallUnit,
				}
				if !strings.HasPrefix(calls[0], "systemd-run ") || !slices.Equal(calls[1:5], wantMid) || !strings.HasPrefix(calls[5], "systemd-run ") || !strings.Contains(calls[5], "--description="+wantDesc) {
					t.Errorf("unexpected call sequence for lock_free:\n%s", callsRaw)
				}
			}
		})
	}
}

// door is a control service with the door of the updates, in front of nothing.
type door struct {
	answer string
	asked  []string
}

func (d *door) RoundTrip(r *http.Request) (*http.Response, error) {
	raw, _ := io.ReadAll(r.Body)
	d.asked = append(d.asked, r.Method+" "+r.URL.String()+" "+string(raw))
	status := http.StatusOK
	if d.answer == "" || r.Header.Get("Nodes-Agent-Token") == "" {
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(d.answer)), Request: r}, nil
}

// A new program has to do this before it is kept: with the state of the agent, and the real question.
func TestTheQuestionOfANewProgram(t *testing.T) {
	p := joined(t)
	d := &door{}
	client = &http.Client{Transport: d}
	check := func() int {
		var out bytes.Buffer
		return run([]string{"update", "--check"}, nil, &out, &out, p.Service)
	}
	for answer, want := range map[string]int{"": 1, "<html>": 1, `{"state":"wait","reason":"x"}`: 0, `{"state":"current"}`: 0} {
		if d.answer = answer; check() != want {
			t.Errorf("%q: not %d", answer, want)
		}
	}
	raw, _ := os.ReadFile(p.Binary())
	want := fmt.Sprintf(`POST https://nodes.%s/nodes/api/agent/update {"platform":"%s-%s","installed":"%x","proven":false,"failed":null}`, testkit.Domain, runtime.GOOS, runtime.GOARCH, sha256.Sum256(raw))
	if d.asked[0] != want {
		t.Errorf("%s, not %s", d.asked[0], want)
	}
	// Its state cannot be read.
	_ = os.WriteFile(filepath.Join(p.StateDir(), "state.json"), []byte("{"), 0o600)
	if check() != 1 {
		t.Error("without a state")
	}
}
