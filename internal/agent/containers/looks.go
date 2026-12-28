package containers

import "time"

// LookEvery is how often a loop looks at Docker when nobody asks it to.
const LookEvery = time.Minute

// Looks is when a loop looks at Docker by the clock. Beside that, it looks whenever somebody asks for it.
//
// After a failure the next look comes soon, and then they get rarer. One outage is seen by many, who all ask for a look: so only its first failure, and then those of the looks that
// were due by the clock, make the wait longer. The others leave the time of the next one as it is: else an outage would count as many, and nobody would see that it is over.
//
// The zero value is due at once. It has no lock of its own.
type Looks struct {
	Next     time.Time
	Failures int  // since the last good look; one that was asked for counts only as the first
	due      bool // the look that runs was due by the clock
}

// Begin is called before each look, and before it is known whether there is one: whole says that a whole look was asked for. It reports whether one is due by the clock.
func (l *Looks) Begin(now time.Time, whole bool) (due bool) {
	l.due = !now.Before(l.Next)
	if l.due || whole && l.Failures == 0 { // in case that the look panics
		l.Next = now.Add(LookEvery)
	}
	return l.due
}

// Failed is called after a look that Docker did not answer. The wait begins with a second, or is LookEvery at once when it is not soon that Docker can be expected.
func (l *Looks) Failed(now time.Time, soon bool) {
	if l.Failures > 0 && !l.due {
		return
	}
	wait := LookEvery
	if soon {
		wait = min(wait, time.Second<<min(l.Failures, 6))
	}
	l.Next = now.Add(wait)
	l.Failures++
}

// Good is called after a look that found everything well.
func (l *Looks) Good(now time.Time) {
	if l.Failures > 0 {
		l.Failures, l.Next = 0, now.Add(LookEvery)
	}
}
