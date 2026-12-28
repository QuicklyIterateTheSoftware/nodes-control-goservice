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

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/update"
)

// busy is how long a command of a person waits for an exchange by the third service, which takes some seconds.
var busy = time.Minute

// starting is how long `update --install` may take. The network starts only after it, and for systemd a command that hangs is a start that failed.
const starting = 20 * time.Second

func updateOptions(errs io.Writer, s service.Service) update.Options {
	return update.Options{Service: s, Version: version, Build: build, Log: slog.New(slog.NewTextHandler(errs, nil)), HTTP: client}
}

// installUpdater is what the start of the network calls. Whatever hangs in it, a file system or systemd: it is over after most, and so is the program.
func installUpdater(ctx context.Context, s service.Service, most time.Duration) error {
	if s.Systemctl == nil {
		s.Systemctl = func(args ...string) error {
			ctx, cancel := context.WithTimeout(ctx, most/4)
			defer cancel()
			cmd := exec.CommandContext(ctx, "systemctl", args...)
			cmd.WaitDelay = time.Second
			out, err := cmd.CombinedOutput()
			if err != nil {
				return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	ended := make(chan error, 1)
	go func() {
		unlock, err := s.Lock(ctx, 0)
		if errors.Is(err, service.ErrBusy) { // whoever has the lock starts the network just now, and sees to the third service itself
			ended <- nil
			return
		}
		if err == nil {
			defer unlock()
			var program string
			if program, err = os.Executable(); err == nil {
				err = s.InstallUpdater(program)
			}
		}
		ended <- err
	}()
	select {
	case err := <-ended:
		return err
	case <-time.After(most):
		return fmt.Errorf("the service that updates the agent could not be installed within %s; the next start of the agent tries it again", most)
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
