// Package door holds the service's session with the public ingress while a machine outside may join, and only then
// (nodes-31).
package door

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Door opens and closes the public join. The database alone decides, and every task looks for itself: there is no
// leader, no message between tasks, and nothing to repair after a restart.
type Door struct {
	// Until is when the last invitation for a machine outside ends, or the zero time without one.
	Until func(ctx context.Context) (time.Time, error)
	// TellEnded tells the public ingress of the download keys that have ended.
	TellEnded func(ctx context.Context) error
	// Serve holds one session until ctx ends, and returns when its last request is answered. It returns an error at once
	// when a setting is wrong.
	Serve func(ctx context.Context) error
	Now   func() time.Time
	Log   *slog.Logger

	once sync.Once
	wake chan struct{}

	mu    sync.Mutex
	holds int
	// taken counts every hold there ever was.
	taken int
}

const (
	lookEvery = time.Second
	// sending is what the lines about ended keys get to leave: the session sends nothing more once its context ends.
	sending = time.Second
	// tryAgain is after a session that ended by itself: a wrong setting does not get right within a second.
	tryAgain = 30 * time.Second
	// reading is for one question to the database.
	reading = 5 * time.Second
)

func (d *Door) init() { d.once.Do(func() { d.wake = make(chan struct{}, 1) }) }

// Hold keeps the door open until release is called: an invitation is being made. Release it after the invitation is
// committed.
func (d *Door) Hold() (release func()) {
	d.init()
	d.mu.Lock()
	d.holds++
	d.taken++
	d.mu.Unlock()
	select {
	case d.wake <- struct{}{}:
	default:
	}
	return sync.OnceFunc(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.holds--
	})
}

func (d *Door) held() (now bool, taken int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.holds > 0, d.taken
}

// state is what Run remembers.
type state struct {
	sessions sync.WaitGroup
	stop     context.CancelFunc // of the open session, nil while the door is closed
	ended    chan error         // what the open session ended with
	until    time.Time          // what the database said last
	blind    bool               // the database could not be read
	notUntil time.Time          // when a session may be opened again after one that ended by itself
}

// Run looks every second, and at once after a Hold, until ctx ends. It returns when the last session has ended.
func (d *Door) Run(ctx context.Context) {
	d.init()
	var s state
	defer s.sessions.Wait()
	for {
		d.look(ctx, &s)
		select {
		case <-ctx.Done():
			return // the sessions end with ctx
		case <-d.wake:
		case <-time.After(lookEvery):
		}
	}
}

func (d *Door) look(ctx context.Context, s *state) {
	if s.stop != nil {
		select {
		case err := <-s.ended:
			s.stop()
			s.stop = nil
			if ctx.Err() != nil {
				return
			}
			s.notUntil = time.Now().Add(tryAgain)
			d.Log.ErrorContext(ctx, "the public join is not open: the session with the public ingress did not start", "error", err, "again", tryAgain)
		default:
		}
	}
	needed, _ := d.needed(ctx, s)
	switch {
	case ctx.Err() != nil:
	case needed && s.stop == nil && !time.Now().Before(s.notUntil):
		d.open(ctx, s)
	case !needed && s.stop != nil:
		d.close(ctx, s)
	}
}

// needed says whether the door has to be open, and how many holds there had been when it began to look. It looks at the
// holds before the database: a hold is released after the commit of its invitation, so one of the two shows it.
func (d *Door) needed(ctx context.Context, s *state) (bool, int) {
	held, taken := d.held()
	asking, cancel := context.WithTimeout(ctx, reading)
	defer cancel()
	until, err := d.Until(asking)
	switch {
	case err == nil:
		s.until, s.blind = until, false
	case ctx.Err() == nil && !s.blind:
		s.blind = true
		d.Log.WarnContext(ctx, "the open invitations cannot be read; the public join goes by what was read last. Said once until it works.", "error", err)
	}
	return held || d.Now().Before(s.until), taken
}

func (d *Door) open(ctx context.Context, s *state) {
	d.Log.InfoContext(ctx, "opening the public join")
	session, stop := context.WithCancel(ctx)
	ended := make(chan error, 1)
	s.stop, s.ended = stop, ended
	s.sessions.Go(func() { ended <- d.Serve(session) })
}

// close ends the session once the public ingress has heard of every key that has ended, unless the door is needed again
// by then. Requests that are under way finish, also beside a new session.
func (d *Door) close(ctx context.Context, s *state) {
	telling, cancel := context.WithTimeout(ctx, reading)
	err := d.TellEnded(telling)
	cancel()
	if err != nil && ctx.Err() == nil {
		d.Log.WarnContext(ctx, "the ended download keys cannot be told before the public join closes; the next session tells them", "error", err)
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(sending):
	}
	needed, taken := d.needed(ctx, s)
	d.mu.Lock()
	defer d.mu.Unlock()
	if needed || d.taken != taken { // a hold that came since then may be over already, and its invitation is in the database
		return
	}
	d.Log.InfoContext(ctx, "closing the public join")
	s.stop()
	s.stop = nil
}
