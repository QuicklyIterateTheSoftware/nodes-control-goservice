package update

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
)

const (
	often    = 5 * time.Second  // between two looks at what is being proven
	proof    = 3 * time.Minute  // how long it may take
	through  = 90 * time.Second // how long both have to run without a new start, and to say how they do after it
	settling = time.Minute      // a contact counts from then on: a program can fail right after its first call
	asleep   = 70 * time.Second // a longer gap between two looks is a machine that slept
	// fresh is how old a status can be: both processes write theirs every 30 s.
	fresh = 40 * time.Second
	// lately is how old the last contact can be of a process that has contact: it calls every 50 s at the latest.
	lately = 2 * time.Minute
)

// verdict is how a proof ended.
type verdict int

const (
	good    verdict = iota
	bad             // with the reason
	stopped         // a person stopped the network process
	other           // a person installed another program
	ended           // the updater itself has to end
)

// prove watches the installed program, which has just been started, until all that before names works at the same time, or the time is over. version is what
// it has to name, "" for any. Nobody is asked: it only reads the status files of the two processes, and what systemd says.
func (u *updater) prove(ctx context.Context, want before, version, sum string) (verdict, string) {
	begin, last := u.Now(), u.Now()
	var net, docker process
	known := false // net and docker are of after begin
	for {
		if !u.Sleep(ctx, often) {
			return ended, ""
		}
		now := u.Now()
		if gap := now.Sub(last); gap > asleep || gap < 0 {
			begin, known = now, false
		}
		last = now
		is, unread := u.installed()
		if unread == nil && is.sum != sum || errors.Is(unread, fs.ErrNotExist) {
			return other, ""
		}
		why := ""
		n, err := u.look(ctx, service.Unit)
		d, err2 := process{active: "inactive"}, error(nil)
		if want.Runs {
			d, err2 = u.look(ctx, service.DockerUnit)
		}
		switch {
		case ctx.Err() != nil:
			return ended, ""
		case unread != nil:
			why = "the program could not be read"
		case err != nil || err2 != nil:
			why = "systemd did not say how it runs"
		case n.stopped():
			return stopped, ""
		case n.waits(): // the machine has just started, and the time begins with the process
			begin, known = now, false
		default:
			if want.Runs && d.stopped() {
				want.Runs, want.Docker = false, false
			}
			// After a start of the machine its process for containers comes when Docker does. Until then the network alone has to work.
			ask := want
			switch was := !u.waiting.IsZero(); {
			case !want.Runs:
			case u.waited(d):
				ask.Runs, ask.Docker = false, false
			case d.waits():
				u.Log.Warn("the process for containers still waits for its start, so nobody asks for it", "after", late)
				want.Runs, want.Docker = false, false
				ask = want
			case was: // it has started, and has its own time
				begin, known = now, false
			}
			if known {
				crashed, again := gone(net, n)
				if crashed {
					return bad, "it ended by itself"
				}
				if want.Runs {
					crashed, too := gone(docker, d)
					if crashed {
						return bad, "its process for containers ended by itself"
					}
					again = again || too
				}
				if again { // by a person
					begin, known = now, false
				}
			}
			if !known {
				net, docker, known = n, d, true
			}
			why = u.lacks(ask, version, n, d, begin, now)
			if why == "" && ask == want {
				return good, ""
			} else if why == "" {
				begin = now // the network has to go on like that
			}
		}
		if now.Sub(begin) >= proof {
			return bad, why + " within 3 minutes"
		}
	}
}

// gone compares two looks at a process: did it end by itself, or did somebody start it again? systemd counts only its own starts, and begins at 0 with
// each of a person's. Without that number any other process counts as the first.
func gone(was, is process) (crashed, again bool) {
	switch {
	case is.restarts >= 0 && was.restarts >= 0:
		return is.restarts > was.restarts, is.restarts < was.restarts || is.restarts == was.restarts && is.pid != 0 && was.pid != 0 && is.pid != was.pid
	default:
		return is.pid != 0 && was.pid != 0 && is.pid != was.pid, false
	}
}

// lacks is what does not work yet, "" for nothing.
func (u *updater) lacks(want before, version string, n, d process, begin, now time.Time) string {
	said := now
	for _, p := range []struct {
		name           string
		asked, contact bool
		is             process
		dir            string
	}{
		{name: "it", asked: true, contact: want.Network, is: n, dir: u.Service.RuntimeDir()},
		{name: "its process for containers", asked: want.Runs, contact: want.Docker, is: d, dir: u.Service.DockerRuntimeDir()},
	} {
		if !p.asked {
			continue
		}
		st := read(p.dir)
		if st.WrittenAt.Before(said) {
			said = st.WrittenAt
		}
		switch {
		case p.is.active != "active" || p.is.pid == 0:
			return p.name + " did not run"
		case now.Sub(st.WrittenAt) > fresh || !st.WrittenAt.After(begin):
			return p.name + " did not say how it does"
		case version != "" && st.Version != version:
			return p.name + " did not run in the new version"
		case p.contact && (st.Service != "ok" || st.LastContact.Before(begin.Add(settling))):
			return p.name + " had no contact with the control service"
		}
	}
	if want.Nodes && !read(u.Service.RuntimeDir()).reaches() {
		return "it reached no other node"
	}
	if said.Before(begin.Add(through)) { // so one that hangs shortly before it is seen, too
		return "it did not run through"
	}
	return ""
}

// notes is what works now. One look can fall into a short break, and then the new program would not be asked for that: so it looks for a minute, unless all
// works before.
func (u *updater) notes(ctx context.Context) (b before, ok bool) {
	for end := u.Now().Add(settling); ; {
		now := u.Now()
		st, dst := read(u.Service.RuntimeDir()), read(u.Service.DockerRuntimeDir())
		contact := func(st status) bool {
			return st.Service == "ok" && now.Sub(st.WrittenAt) <= fresh && now.Sub(st.LastContact) <= lately
		}
		b.Network = b.Network || contact(st)
		b.Nodes = b.Nodes || now.Sub(st.WrittenAt) <= fresh && st.reaches()
		d, err := u.look(ctx, service.DockerUnit)
		if err == nil && !d.stopped() {
			b.Runs = b.Runs || d.active == "active" && now.Sub(dst.WrittenAt) <= fresh
			b.Docker = b.Docker || b.Runs && contact(dst)
		}
		if b.Network && b.Nodes && (b.Docker || err == nil && d.stopped()) || !u.Now().Before(end) {
			return b, ctx.Err() == nil
		}
		if !u.Sleep(ctx, often) {
			return b, false
		}
	}
}
