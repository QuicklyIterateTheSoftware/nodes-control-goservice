package enginetest

import (
	"fmt"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

type spyTB struct {
	testing.TB
	errors []string
}

func (s *spyTB) Errorf(format string, args ...any) {
	s.errors = append(s.errors, fmt.Sprintf(format, args...))
}

func TestExitIfRunning(t *testing.T) {
	spy := &spyTB{TB: t}
	d := New(spy, WithRestartDelay(time.Hour))
	d.Load("app:1", Image{})
	c := engine.New(d.Socket)

	// Missing container: returns false without failing the test.
	if d.ExitIfRunning("missing", 1) {
		t.Fatal("ExitIfRunning reported true for a missing container")
	}

	// Created but not yet running: returns false without failing the test.
	id, _, err := c.Create(t.Context(), engine.Spec{Name: "one", Image: "app:1"})
	if err != nil {
		t.Fatal(err)
	}
	if d.ExitIfRunning(id, 1) {
		t.Fatal("ExitIfRunning reported true for a created container")
	}

	// Running container: exits with code and returns true.
	if _, err := c.Start(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if !d.ExitIfRunning(id, 7) {
		t.Fatal("ExitIfRunning reported false for a running container")
	}
	got, ok := d.Container(id)
	if !ok || got.State.Running || got.State.ExitCode != 7 {
		t.Fatalf("unexpected container state after ExitIfRunning: ok=%v state=%+v", ok, got.State)
	}

	// Already exited container: returns false without failing the test.
	if d.ExitIfRunning(id, 2) {
		t.Fatal("ExitIfRunning reported true for an already exited container")
	}

	// Restarting container: returns false without failing the test.
	restartingID, _, err := c.Create(t.Context(), engine.Spec{
		Name:          "restarting",
		Image:         "app:1",
		Restart: engine.RestartPolicy{Name: "always"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(t.Context(), restartingID); err != nil {
		t.Fatal(err)
	}
	if !d.ExitIfRunning(restartingID, 3) {
		t.Fatal("ExitIfRunning reported false for a running restarting-policy container")
	}
	got, ok = d.Container(restartingID)
	if !ok || !got.State.Restarting {
		t.Fatalf("expected restarting state, got ok=%v state=%+v", ok, got.State)
	}
	if d.ExitIfRunning(restartingID, 4) {
		t.Fatal("ExitIfRunning reported true for a restarting container")
	}

	if len(spy.errors) != 0 {
		t.Fatalf("ExitIfRunning unexpectedly reported errors: %v", spy.errors)
	}

	// Existing Exit stays strict on missing and non-running containers.
	d.Exit("missing", 1)
	d.Exit(id, 1)
	if len(spy.errors) != 2 {
		t.Fatalf("expected 2 strict errors from Exit, got %d: %v", len(spy.errors), spy.errors)
	}
}
