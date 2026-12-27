package agent

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// watched runs live, with looks that find these, and returns what systemd was told and what the log says.
func watched(t *testing.T, systemd bool, looks ...glance) (told []bool, text string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		a := &agent{state: &State{}, routes: make(chan struct{}, 1), o: Options{
			Alive: 10 * time.Second, Log: slog.New(slog.NewTextHandler(&log, nil)),
			Notify: func(watch bool) bool { told = append(told, watch); return systemd },
		}}
		works := func() (bool, bool) {
			now := looks[0]
			if looks = looks[1:]; len(looks) == 0 {
				cancel()
			}
			time.Sleep(now.takes)
			return now.works, now.routed
		}
		a.works.Store(&works)
		a.live(ctx)
		text = log.String()
	})
	return told, text
}

type glance struct {
	works, routed bool
	takes         time.Duration
}

// An agent that hangs does harm only by the routes that it keeps.
func TestSystemdWatchesWhileThereAreRoutes(t *testing.T) {
	for _, c := range []struct {
		name  string
		looks []glance
		told  []bool
	}{
		{"no routes", []glance{{works: true}, {}, {}, {works: true}}, nil},
		{"routes come and go", []glance{{works: true}, {works: true, routed: true}, {works: true, routed: true}, {works: true}, {works: true}}, []bool{true, true, false}},
		{"it hangs with routes", []glance{{works: true, routed: true}, {routed: true}, {routed: true}}, []bool{true}},
		{"it hangs before there are routes", []glance{{}, {routed: true}, {routed: true}}, []bool{true}},
		{"it hangs, and the routes are gone", []glance{{works: true, routed: true}, {routed: true}, {}, {}}, []bool{true, false}},
	} {
		if told, _ := watched(t, true, c.looks...); !slices.Equal(told, c.told) {
			t.Errorf("%s: systemd was told %v, not %v", c.name, told, c.told)
		}
	}
}

// Between two meshes nobody knows of the routes: what systemd was told stays.
func TestTheWatchBetweenTwoMeshes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var told []bool
		a := &agent{state: &State{}, routes: make(chan struct{}, 1), o: Options{
			Alive: 10 * time.Second, Log: slog.New(slog.DiscardHandler), Notify: func(watch bool) bool { told = append(told, watch); return true },
		}}
		works := func() (bool, bool) { return true, true }
		a.works.Store(&works)
		ctx, cancel := context.WithCancel(t.Context())
		go a.live(ctx)
		time.Sleep(time.Second)
		a.works.Store(nil)
		time.Sleep(time.Minute)
		if cancel(); !slices.Equal(told, []bool{true}) {
			t.Errorf("%v", told)
		}
		synctest.Wait()
	})
}

// The routes do not wait for the next look.
func TestTheWatchBeginsWithTheRoutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		told, routed := 0, false
		a := &agent{state: &State{}, routes: make(chan struct{}, 1), o: Options{Alive: 10 * time.Second, Notify: func(bool) bool { told++; return true }}}
		works := func() (bool, bool) { return true, routed }
		a.works.Store(&works)
		ctx, cancel := context.WithCancel(t.Context())
		go a.live(ctx)
		synctest.Wait()
		routed = true
		a.routes <- struct{}{}
		if synctest.Wait(); told != 1 {
			t.Errorf("told %d times", told)
		}
		cancel()
		synctest.Wait()
	})
}

// A disk that hangs while the state is written is no reason to end an agent whose packets move.
func TestTheWatchdogWaitsForNoDisk(t *testing.T) {
	fed := make(chan bool)
	a := &agent{state: &State{}, o: Options{Alive: time.Millisecond, Notify: func(bool) bool { fed <- true; return true }, StateDir: t.TempDir()}}
	works := func() (bool, bool) { return true, true }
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
	for _, c := range []struct{ systemd, routed, ends bool }{{true, true, true}, {false, true, false}, {true, false, false}} {
		_, text := watched(t, c.systemd, glance{works: true, routed: c.routed}, glance{routed: c.routed}, glance{routed: c.routed})
		if strings.Count(text, "does not work as it has to") != 1 || strings.Contains(text, "systemd") != c.ends || strings.Contains(text, "stood still") {
			t.Errorf("%+v: %s", c, text)
		}
	}
}

func TestALookThatComesLate(t *testing.T) {
	for takes, said := range map[time.Duration]int{9 * time.Second: 0, 12 * time.Second: 1} {
		if told, text := watched(t, true, glance{works: true, takes: takes}, glance{works: true}); strings.Count(text, "stood still") != said || len(told) != 0 {
			t.Errorf("%s: %v, %s", takes, told, text)
		}
	}
}
