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
