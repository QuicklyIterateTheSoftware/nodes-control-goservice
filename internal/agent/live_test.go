package agent

import (
	"context"
	"testing"
	"time"
)

// A disk that hangs while the state is written is no reason to end an agent whose packets move.
func TestTheWatchdogWaitsForNoDisk(t *testing.T) {
	fed := make(chan string)
	a := &agent{state: &State{}, o: Options{Alive: time.Millisecond, Notify: func(s string) { fed <- s }, StateDir: t.TempDir()}}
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
