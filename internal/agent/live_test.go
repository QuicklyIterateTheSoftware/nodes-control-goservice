package agent

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// A disk that hangs while the state is written is no reason to end an agent whose packets move.
func TestTheWatchdogWaitsForNoDisk(t *testing.T) {
	fed := make(chan bool)
	a := &agent{state: &State{}, o: Options{Alive: time.Millisecond, Notify: func() bool { fed <- true; return true }, StateDir: t.TempDir()}}
	works := func() bool { return true }
	a.works.Store(&works)
	writes, disk := make(chan struct{}), make(chan struct{})
	go a.save(func(*State) { close(writes); <-disk })
	<-writes
	defer close(disk)
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() { defer close(ended); a.live(ctx) }()
	for range 3 {
		select {
		case <-fed:
		case <-time.After(5 * time.Second):
			t.Fatal("it waits for the disk")
		}
	}
	cancel()
	for {
		select {
		case <-fed:
		case <-ended:
			return
		}
	}
}

// What systemd does is said only where it does it.
func TestWhatIsSaidOfAnAgentThatHangs(t *testing.T) {
	for _, watched := range []bool{false, true} {
		var log bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		a := &agent{state: &State{}, o: Options{Alive: time.Millisecond, Notify: func() bool { return watched }, Log: slog.New(slog.NewTextHandler(&log, nil))}}
		looks := 0
		works := func() bool {
			looks++
			if looks == 5 {
				cancel()
			}
			return looks == 1
		}
		a.works.Store(&works)
		a.live(ctx)
		if text := log.String(); strings.Count(text, "does not work as it has to") != 1 || strings.Contains(text, "systemd") != watched {
			t.Errorf("watched %v: %s", watched, text)
		}
	}
}
