package containers

import (
	"slices"
	"testing"
	"time"
)

// An outage of hours, in which somebody asks for a look each second, or nobody does, or Docker hangs: the looks by the clock get rarer, and there is always a next one.
func TestLooksOfALongOutage(t *testing.T) {
	const s = time.Second
	for name, c := range map[string]struct {
		asked bool
		takes time.Duration
		want  []time.Duration // when the first looks by the clock begin
	}{
		"nobody asks":         {false, 0, []time.Duration{1 * s, 3 * s, 7 * s, 15 * s, 31 * s, 63 * s, 123 * s, 183 * s}},
		"somebody does":       {true, 0, []time.Duration{1 * s, 3 * s, 7 * s, 15 * s, 31 * s, 63 * s, 123 * s, 183 * s}},
		"nobody, and hangs":   {false, 30 * s, []time.Duration{31 * s, 63 * s, 97 * s, 135 * s, 181 * s, 243 * s, 333 * s}},
		"somebody, and hangs": {true, 30 * s, []time.Duration{60 * s, 120 * s, 180 * s, 240 * s, 300 * s, 390 * s, 480 * s}},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Unix(1_000_000, 0)
			now := start
			l := Looks{Next: start.Add(LookEvery)}
			var began []time.Duration
			look := func(asked bool) {
				at := now.Sub(start)
				if due := l.Begin(now, asked); due {
					began = append(began, at)
				} else if !asked {
					return
				}
				now = now.Add(c.takes)
				l.Failed(now, true)
			}
			look(true) // an outage is seen first by somebody who asks
			for now.Sub(start) < 3*time.Hour {
				if c.takes == 0 || !c.asked {
					now = now.Add(s)
				}
				look(c.asked)
			}
			if len(began) < len(c.want) || !slices.Equal(began[:len(c.want)], c.want) {
				t.Errorf("the looks by the clock came at %v, want %v", began[:min(len(began), len(c.want))], c.want)
			}
			if most := int(3*time.Hour/LookEvery) + 6; len(began) > most || len(began) < int(3*time.Hour/(2*time.Minute)) {
				t.Errorf("%d looks by the clock in 3 hours, want at most %d and at least one in two minutes", len(began), most)
			}
			l.Begin(now, true)
			l.Good(now)
			if l.Failures != 0 || !l.Next.Equal(now.Add(LookEvery)) {
				t.Errorf("after a good look: %d failures, the next in %s", l.Failures, l.Next.Sub(now))
			}
		})
	}
}

func TestShortAndWholeLooksWhileWell(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	first := start.Add(LookEvery)
	l := Looks{Next: first}

	// A short look before Next leaves the scheduled whole look where it is.
	if due := l.Begin(start.Add(30*time.Second), false); due {
		t.Fatal("a short look before Next was reported as due")
	}
	if !l.Next.Equal(first) {
		t.Fatalf("a short look moved Next by %s", l.Next.Sub(first))
	}

	// Once the clock reaches Next, a whole look is due and Next moves by LookEvery.
	if due := l.Begin(first, false); !due {
		t.Fatal("a look at Next was not reported as due")
	}
	second := first.Add(LookEvery)
	if !l.Next.Equal(second) {
		t.Fatalf("after a due look Next is %s from it, want %s", l.Next.Sub(first), LookEvery)
	}

	// An asked whole look while well moves Next to LookEvery from now.
	at := first.Add(20 * time.Second)
	if due := l.Begin(at, true); due {
		t.Fatal("an asked whole look before Next was reported as due")
	}
	if !l.Next.Equal(at.Add(LookEvery)) {
		t.Fatalf("an asked whole look put Next %s ahead, want %s", l.Next.Sub(at), LookEvery)
	}
}

func TestFirstFailureOfAShortLook(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	l := Looks{Next: start.Add(LookEvery)}

	at := start.Add(30 * time.Second)
	if due := l.Begin(at, false); due {
		t.Fatal("a short look before Next was reported as due")
	}
	l.Failed(at, true)
	if l.Failures != 1 || !l.Next.Equal(at.Add(time.Second)) {
		t.Fatalf("after the first failure of a short look: %d failures, next in %s, want 1 and 1s", l.Failures, l.Next.Sub(at))
	}
}

func TestFailureWhenDockerIsNotExpectedSoon(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	l := Looks{Next: start.Add(LookEvery)}

	l.Begin(start, true)
	l.Failed(start, false)
	first := start.Add(LookEvery)
	if l.Failures != 1 || !l.Next.Equal(first) {
		t.Fatalf("after a failure with soon=false: %d failures, next in %s, want 1 and %s", l.Failures, l.Next.Sub(start), LookEvery)
	}

	// A non-due failure before Next leaves both Failures and Next alone.
	l.Begin(start.Add(10*time.Second), true)
	l.Failed(start.Add(10*time.Second), false)
	if l.Failures != 1 || !l.Next.Equal(first) {
		t.Fatalf("after a non-due failure: %d failures, next moved by %s", l.Failures, l.Next.Sub(first))
	}

	// The next due failure still waits LookEvery.
	if due := l.Begin(first, false); !due {
		t.Fatal("the look at Next was not due")
	}
	l.Failed(first, false)
	if l.Failures != 2 || !l.Next.Equal(first.Add(LookEvery)) {
		t.Fatalf("after a second due failure with soon=false: %d failures, next in %s, want 2 and %s", l.Failures, l.Next.Sub(first), LookEvery)
	}
}

func TestSecondOutageAfterGoodBeginsAtASecond(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	now := start
	l := Looks{Next: start.Add(LookEvery)}

	// First outage backs off across several clock-driven failures.
	l.Begin(now, true)
	l.Failed(now, true) // 1s
	for _, want := range []time.Duration{2 * time.Second, 4 * time.Second} {
		now = l.Next
		if !l.Begin(now, false) {
			t.Fatalf("at %s: expected due look", now.Sub(start))
		}
		l.Failed(now, true)
		if got := l.Next.Sub(now); got != want {
			t.Fatalf("wait is %s, want %s", got, want)
		}
	}

	// Recovery resets Failures and schedules the next whole look in LookEvery.
	now = l.Next
	l.Begin(now, false)
	l.Good(now)
	if l.Failures != 0 || !l.Next.Equal(now.Add(LookEvery)) {
		t.Fatalf("after Good: %d failures, next in %s, want 0 and %s", l.Failures, l.Next.Sub(now), LookEvery)
	}

	// A second outage starts fresh at 1 s.
	now = now.Add(10 * time.Second)
	l.Begin(now, false)
	l.Failed(now, true)
	if l.Failures != 1 || !l.Next.Equal(now.Add(time.Second)) {
		t.Fatalf("after a second outage: %d failures, next in %s, want 1 and 1s", l.Failures, l.Next.Sub(now))
	}
}
