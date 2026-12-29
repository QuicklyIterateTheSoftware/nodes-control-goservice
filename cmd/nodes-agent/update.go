package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/update"
)

// busy is how long a command of a person waits for an exchange by the third service, which takes some seconds.
var busy = time.Minute

// starting is how long `update --install` may take. The network starts only after it, and for systemd a command that hangs is a start that failed.
const starting = 20 * time.Second

// retryCallTimeout is the per-systemctl timeout used by `update --install --retry` inside its detached transient unit.
// It exceeds TrialUnit's TimeoutStartSec (30s) so slow machines are not cut off mid-trial.
var retryCallTimeout = 60 * time.Second

// retryBackoff is the wait after each failed attempt of `update --install --retry`.
var retryBackoff = []time.Duration{
	15 * time.Second,
	30 * time.Second,
	time.Minute,
	2 * time.Minute,
	5 * time.Minute,
}

// startUpdaterInstall launches the detached transient unit for `update --install --retry`; tests may replace it.
var startUpdaterInstall func(ctx context.Context, program string) error

func updateOptions(errs io.Writer, s service.Service) update.Options {
	return update.Options{Service: s, Version: version, Build: build, Log: slog.New(slog.NewTextHandler(errs, nil)), HTTP: client}
}

func runSystemctl(ctx context.Context, timeout time.Duration) func(args ...string) error {
	return func(args ...string) error {
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(callCtx, "systemctl", args...)
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
}

func updaterInstallDescription(hash string) string {
	return "Install nodes-agent updater (" + hash + ")"
}

func updaterInstallUnitArgs(program, hash string) []string {
	return []string{
		"--quiet",
		"--no-block",
		"--collect",
		"--unit=" + service.UpdateInstallUnit,
		"--description=" + updaterInstallDescription(hash),
		"-p", "KillMode=mixed",
		"-p", "TimeoutStopSec=30",
		"-p", "Environment=GOMEMLIMIT=32MiB",
		program, "update", "--install", "--retry",
	}
}

func systemctlOutput(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func updaterInstallActive(ctx context.Context) bool {
	out, _ := systemctlOutput(ctx, "is-active", service.UpdateInstallUnit)
	switch out {
	case "active", "activating", "reloading":
		return true
	}
	return false
}

func updaterInstallUnitDescription(ctx context.Context) string {
	out, err := systemctlOutput(ctx, "show", "-p", "Description", "--value", service.UpdateInstallUnit)
	if err != nil {
		return ""
	}
	return out
}

func updaterInstallMatches(ctx context.Context, wantDesc string) bool {
	return updaterInstallActive(ctx) && updaterInstallUnitDescription(ctx) == wantDesc
}

func launchUpdaterInstall(ctx context.Context, program string) error {
	path, err := exec.LookPath("systemd-run")
	if err != nil {
		return err
	}
	hash, err := service.FileSHA256(program)
	if err != nil {
		return err
	}
	wantDesc := updaterInstallDescription(hash)
	args := updaterInstallUnitArgs(program, hash)
	run := func() error {
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("systemd-run: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	err = run()
	if err == nil || ctx.Err() != nil {
		return err
	}
	if updaterInstallActive(ctx) {
		if ctx.Err() != nil {
			return err
		}
		if updaterInstallUnitDescription(ctx) == wantDesc {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		stop := exec.CommandContext(ctx, "systemctl", "stop", service.UpdateInstallUnit)
		stop.WaitDelay = time.Second
		_ = stop.Run()
	}
	if ctx.Err() != nil {
		return err
	}
	reset := exec.CommandContext(ctx, "systemctl", "reset-failed", service.UpdateInstallUnit)
	reset.WaitDelay = time.Second
	_ = reset.Run()
	if ctx.Err() != nil {
		return err
	}
	if err2 := run(); err2 != nil {
		if ctx.Err() == nil && updaterInstallMatches(ctx, wantDesc) {
			return nil
		}
		return err2
	}
	return nil
}

// installUpdater is what the start of the network calls. Whatever hangs in it, a file system or systemd: it is over after most, and so is the program.
// On the common healthy path it exits at once with zero systemd-run/systemctl calls. When the updater needs installation or repair, it hands off to a
// detached transient unit via systemd-run --no-block so slow machines never delay the network start; if systemd-run is absent, it falls back inline within most.
func installUpdater(ctx context.Context, s service.Service, most time.Duration) error {
	deadline := time.Now().Add(most)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	launch := startUpdaterInstall
	ended := make(chan error, 1)
	go func() {
		ended <- installUpdaterOnce(ctx, deadline, s, launch)
	}()
	timer := time.NewTimer(most)
	defer timer.Stop()
	select {
	case err := <-ended:
		return err
	case <-timer.C:
		return fmt.Errorf("the service that updates the agent could not be installed within %s; the next start of the agent tries it again", most)
	}
}

func installUpdaterOnce(ctx context.Context, deadline time.Time, s service.Service, launch func(ctx context.Context, program string) error) error {
	// The updater reads the address of the control service from a file of root, which its unit may not write. On a node that has joined before there was one, only
	// the second process would write it, and that starts later than this.
	_, unwritten := agent.EnsureControl(s.StateDir(), s.ControlFile())
	unlock, err := s.Lock(ctx, 0)
	if errors.Is(err, service.ErrBusy) { // whoever has the lock starts the network just now, and sees to the third service itself
		return nil
	}
	if err != nil {
		return err
	}
	program, err := os.Executable()
	if err != nil {
		unlock()
		return err
	}
	need, err := s.NeedsUpdater(program)
	unlock()
	if err != nil || !need {
		return err
	}

	// Launch a detached transient unit so slow systemctl calls never hold up ExecStartPre or the network start.
	if launch == nil && s.Systemctl == nil {
		launch = launchUpdaterInstall
	}
	if launch != nil {
		err = launch(ctx, program)
		if err == nil {
			return nil
		}
		if !errors.Is(err, exec.ErrNotFound) {
			return errors.Join(err, unwritten)
		}
	}

	// Fallback when systemd-run is absent (or in-process tests with a stubbed Systemctl): install inline within the remaining budget.
	unlock, err = s.Lock(ctx, 0)
	if errors.Is(err, service.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	if s.Systemctl == nil {
		rem := time.Until(deadline)
		if rem <= 0 {
			return ctx.Err()
		}
		perCall := rem / 3
		if perCall <= 0 {
			perCall = rem
		}
		s.Systemctl = runSystemctl(ctx, perCall)
	}
	if err = s.InstallUpdater(program); err != nil {
		err = errors.Join(err, unwritten)
	}
	return err
}

// installUpdaterRetry runs inside the detached transient unit launched by `update --install`.
// It uses a generous per-systemctl timeout and bounded backoff retries, never holding the lock while sleeping,
// and exits cleanly if the agent is uninstalled, superseded by a newer binary, or cancelled.
func installUpdaterRetry(ctx context.Context, errs io.Writer, s service.Service) error {
	log := slog.New(slog.NewTextHandler(errs, nil))
	if !s.Installed() {
		return nil
	}
	initialBin, err := os.Stat(s.Binary())
	if err != nil {
		return nil
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	if s.Root == "" {
		if self, err := os.Stat(program); err != nil || !os.SameFile(self, initialBin) {
			return nil
		}
	}
	if s.Systemctl == nil {
		s.Systemctl = runSystemctl(ctx, retryCallTimeout)
	}
	stillCurrent := func() bool {
		if !s.Installed() {
			return false
		}
		now, err := os.Stat(s.Binary())
		return err == nil && os.SameFile(initialBin, now) && initialBin.Size() == now.Size() && initialBin.ModTime().Equal(now.ModTime())
	}

	attempt := func() (done bool, err error) {
		if ctx.Err() != nil || !stillCurrent() {
			return true, nil
		}
		unlock, err := s.Lock(ctx, 0)
		if err != nil {
			if ctx.Err() != nil {
				return true, nil
			}
			return false, err
		}
		defer unlock()
		if !stillCurrent() {
			return true, nil
		}
		_, unwritten := agent.EnsureControl(s.StateDir(), s.ControlFile())
		if err := s.InstallUpdater(program); err != nil {
			if ctx.Err() != nil {
				return true, nil
			}
			return false, errors.Join(err, unwritten)
		}
		return true, nil
	}

	for i := 0; ; i++ {
		done, err := attempt()
		if done {
			return err
		}
		if i >= len(retryBackoff) {
			return err
		}
		delay := retryBackoff[i]
		log.Info("the service that updates the agent could not be installed yet; retrying", "attempt", i+1, "in", delay, "error", err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func sayUpdates(out io.Writer, s service.Service) {
	if s.UpdaterEnabled() {
		fmt.Fprintln(out, "The agent updates itself, as root, to the version that the control service offers. To switch that off: sudo systemctl disable --now "+strings.TrimSuffix(service.UpdateUnit, ".service"))
	}
}

func there(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
