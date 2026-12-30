package door_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/door"
)

// store is the database.
type store struct {
	mu    sync.Mutex
	until time.Time
	away  error
	// read is called after each answer was made, and before the door has it.
	read func()
}

func (s *store) set(until time.Time, away error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.until, s.away = until, away
}

func (s *store) Until(context.Context) (time.Time, error) {
	s.mu.Lock()
	until, away, read := s.until, s.away, s.read
	s.mu.Unlock()
	if read != nil {
		read()
	}
	return until, away
}

// task is one door and what it did.
type task struct {
	*door.Door
	mu    sync.Mutex
	did   []string
	open  int
	wrong error         // what Serve answers at once
	drain time.Duration // how long a session has requests after its end
	log   strings.Builder
}

func (k *task) Write(b []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.log.Write(b)
}

func (k *task) do(what string, sessions int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.did = append(k.did, what)
	k.open += sessions
}

// took is what the door did since the last call, and how many sessions are open.
func (k *task) took() (string, int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	did := strings.Join(k.did, " ")
	k.did = nil
	return did, k.open
}

func (k *task) said(what string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return strings.Count(k.log.String(), what)
}

// run starts a door over s. stop ends it, and returns once it has ended.
func run(t *testing.T, s *store, change func(*task)) (k *task, stop func()) {
	t.Helper()
	k = &task{}
	k.Door = &door.Door{
		Until: s.Until, Now: time.Now, Log: slog.New(slog.NewTextHandler(k, nil)),
		TellEnded: func(context.Context) error { k.do("tell", 0); return nil },
		Serve: func(ctx context.Context) error {
			if k.wrong != nil {
				k.do("fail", 0)
				return k.wrong
			}
			k.do("open", 1)
			<-ctx.Done()
			k.do("close", -1)
			time.Sleep(k.drain)
			return nil
		},
	}
	if change != nil {
		change(k)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		k.Run(ctx)
	}()
	stop = sync.OnceFunc(func() {
		cancel()
		<-ended
	})
	t.Cleanup(stop)
	return k, stop
}

func (k *task) expect(t *testing.T, when, did string, open int) {
	t.Helper()
	synctest.Wait()
	if got, sessions := k.took(); got != did || sessions != open {
		t.Errorf("%s: it did %q and has %d sessions, want %q and %d", when, got, sessions, did, open)
	}
}

func TestTheDoorFollowsTheDatabase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &store{}
		one, _ := run(t, s, nil)
		two, _ := run(t, s, nil)
		both := func(when, did string, open int) {
			t.Helper()
			one.expect(t, when+", one task", did, open)
			two.expect(t, when+", the other", did, open)
		}
		time.Sleep(time.Minute)
		both("without an invitation", "", 0)

		s.set(time.Now().Add(time.Hour), nil)
		time.Sleep(time.Second)
		both("with one", "open", 1)
		time.Sleep(time.Hour - 2*time.Second)
		both("until it ends", "", 1)
		time.Sleep(4 * time.Second) // nobody calls
		both("after its end", "tell close", 0)

		s.set(time.Now().Add(time.Hour), nil)
		time.Sleep(time.Second)
		both("with another one", "open", 1)
		s.set(time.Time{}, nil)
		time.Sleep(3 * time.Second)
		both("taken back", "tell close", 0)

		// A restart: the first look is at once, and the database alone decides.
		s.set(time.Now().Add(time.Hour), nil)
		again, _ := run(t, s, nil)
		again.expect(t, "a new task", "open", 1)
	})
}

func TestAHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &store{}
		k, _ := run(t, s, nil)
		k.expect(t, "closed", "", 0)
		time.Sleep(300 * time.Millisecond) // between two looks
		release := k.Hold()
		k.expect(t, "at once", "open", 1)
		other := k.Hold()
		release()
		release() // counts once
		time.Sleep(time.Minute)
		k.expect(t, "with the other hold", "", 1)
		other()
		time.Sleep(3 * time.Second)
		k.expect(t, "without a hold", "tell close", 0)

		// The invitation of a hold is stored before its release, and keeps the session.
		release = k.Hold()
		k.expect(t, "a new hold", "open", 1)
		s.set(time.Now().Add(time.Hour), nil)
		release()
		time.Sleep(time.Minute)
		k.expect(t, "its invitation", "", 1)
	})
}

// A hold is released after the commit of its invitation. So the door looks at the holds first: the other way round it
// misses both when the commit and the release come between.
func TestTheInvitationIsStoredWhileTheDoorLooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &store{}
		k, _ := run(t, s, nil)
		release := k.Hold()
		k.expect(t, "the hold", "open", 1)
		s.mu.Lock()
		s.read = sync.OnceFunc(func() { // the database has answered: no invitation
			s.set(time.Now().Add(time.Hour), nil)
			release()
		})
		s.mu.Unlock()
		time.Sleep(time.Minute)
		k.expect(t, "stored and released during the look", "", 1)
	})
}

// A hold that comes while the door closes keeps the session, also when it is over again before the end.
func TestAHoldDuringTheClosing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &store{}
		k, _ := run(t, s, nil)
		release := k.Hold()
		k.expect(t, "open", "open", 1)
		release()
		time.Sleep(1500 * time.Millisecond) // it told the ended keys, and waits
		k.expect(t, "closing", "tell", 1)
		release = k.Hold()
		time.Sleep(5 * time.Second)
		k.expect(t, "a hold in time", "", 1)

		// The last read before the end answers "none", and only then come the hold, its invitation and its release.
		release()
		reads := 0
		s.mu.Lock()
		s.read = func() {
			if reads++; reads == 2 {
				quick := k.Hold()
				s.set(time.Now().Add(time.Hour), nil)
				quick()
			}
		}
		s.mu.Unlock()
		time.Sleep(time.Minute)
		k.expect(t, "a quick invitation at the last moment", "tell", 1)
	})
}

// The ended keys are told while the session can still send, and get a second for it.
func TestTheEndedKeysAreToldBeforeTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &store{}
		var told, closed time.Time
		k, _ := run(t, s, func(k *task) {
			k.TellEnded = func(context.Context) error { told = time.Now(); return errors.New("it is away") }
			k.Serve = func(ctx context.Context) error { <-ctx.Done(); closed = time.Now(); return nil }
		})
		release := k.Hold()
		synctest.Wait()
		release()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if told.IsZero() || closed.Sub(told) < time.Second {
			t.Errorf("told at %s, closed at %s", told, closed)
		}
	})
}

func TestTheDatabaseIsAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		away := errors.New("it is away")
		s := &store{away: away}
		k, _ := run(t, s, nil)
		time.Sleep(time.Minute)
		k.expect(t, "nothing is known", "", 0)
		end := time.Now().Add(time.Hour)
		s.set(end, nil)
		time.Sleep(time.Second)
		k.expect(t, "it is back", "open", 1)
		s.set(time.Time{}, away)
		time.Sleep(30 * time.Minute)
		k.expect(t, "what is known holds", "", 1)
		time.Sleep(time.Until(end) + 3*time.Second)
		k.expect(t, "and no longer than that", "tell close", 0)
		if n := k.said("level=WARN"); n != 2 {
			t.Errorf("%d warnings, want one for each time it was away", n)
		}
	})
}

func TestASessionThatDoesNotStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &store{until: time.Now().Add(time.Hour)}
		k, _ := run(t, s, func(k *task) { k.wrong = errors.New("a wrong setting") })
		time.Sleep(29 * time.Second)
		k.expect(t, "at first", "fail", 0)
		time.Sleep(4 * time.Second)
		k.expect(t, "after 30 s", "fail", 0)
		if n := k.said("level=ERROR"); n != 2 {
			t.Errorf("said %d times, want once for each try", n)
		}
	})
}

// Requests that are under way finish beside a new session, and Run waits for them.
func TestASessionThatDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &store{}
		k, stop := run(t, s, func(k *task) { k.drain = 5 * time.Minute })
		release := k.Hold()
		k.expect(t, "open", "open", 1)
		release()
		time.Sleep(3 * time.Second)
		k.expect(t, "closed, and still draining", "tell close", 0)
		k.Hold()
		k.expect(t, "a new session beside it", "open", 1)
		began := time.Now()
		stop()
		if took := time.Since(began); took != 5*time.Minute {
			t.Errorf("Run ended after %s, not with the last request", took)
		}
		if did, _ := k.took(); !slices.Equal(strings.Fields(did), []string{"close"}) {
			t.Errorf("at the end: %q", did)
		}
	})
}
