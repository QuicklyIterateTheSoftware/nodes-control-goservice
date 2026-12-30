package agent

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/uses"
)

// RelaySocket is where the relay of the network that this node shares gets its packets. It is in the state directory because the
// container has that place mounted, and the runtime directory is another one after each start.
func RelaySocket(stateDir string) string { return filepath.Join(stateDir, "relay", "relay.sock") }

// use goes on with the shared networks that this node uses. The mesh is there.
func (a *agent) use() {
	m := a.mesh
	u := uses.Start(uses.Options{
		Dir: a.o.StateDir, Machine: a.o.Routes(a.list.Self.Addr), Log: a.o.Log, Now: a.o.Now, Pace: a.o.Pace,
		Reaches: m.Reaches, Check: func() netip.AddrPort { _, now, _ := m.Relay(); return now.Check },
		Inside: a.serviceInside, Ask: a.ask, Changed: a.soon, Open: m.Open,
		Routes: func() {
			select {
			case a.routes <- struct{}{}:
			default:
			}
		},
	}, a.list)
	a.mu.Lock()
	a.uses = u
	a.mu.Unlock()
	works := func() (bool, bool) { return m.Alive(time.Now(), hanging) && !u.Overdue(), u.Routed() }
	a.works.Store(&works)
}

// serviceInside reports whether the control service has its address in a subnet.
func (a *agent) serviceInside(ctx context.Context, subnet netip.Prefix) (bool, error) {
	u, err := url.Parse(a.client.Base)
	if err != nil {
		return false, err
	}
	asking, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := a.line.Lookup(asking, "ip", u.Hostname())
	if err != nil || len(addrs) == 0 {
		a.mu.Lock()
		addrs = append(addrs[:0:0], a.state.Addresses...)
		a.mu.Unlock()
		if len(addrs) == 0 {
			return false, errors.Join(err, errors.New("it was never reached at its own address"))
		}
	}
	for _, at := range addrs {
		if subnet.Contains(at.Unmap()) {
			return true, nil
		}
	}
	return false, nil
}

// ask gets a whole list from the control service as it is now. When that is behind the routes on trial, it is asked on a new connection
// that can only go into the tunnel, and through no other node: any other answer says nothing of them.
func (a *agent) ask(ctx context.Context, inside bool) (*control.List, error) {
	c := a.client
	if inside {
		l := newLine(Outside{Lookup: a.line.Lookup, Dial: a.o.Through, Roots: a.line.Roots}, a.line.known(), nil)
		client := l.client()
		defer client.CloseIdleConnections()
		c = c.With(&http.Client{Transport: client.Transport, CheckRedirect: client.CheckRedirect})
	}
	raw, _, err := c.Peers(ctx, "", 0)
	if err != nil {
		return nil, err
	}
	key, _, err := a.state.publicKeys()
	if err != nil {
		return nil, err
	}
	l, err := control.ParseList(raw, key)
	if err == nil && l.Self.ID != c.ID {
		err = errors.New("the list is for another node")
	}
	return l, err
}

// shares and used are for the report and the status. They have a.mu.
func (a *agent) shares() (out []control.ReportedShare) {
	l, err := a.state.list()
	if err != nil || a.mesh == nil {
		return nil
	}
	for _, s := range l.Self.Shares {
		r := control.ReportedShare{Subnet: s.Subnet.String(), State: control.ShareWaiting}
		up, now, problem := a.mesh.Relay()
		switch {
		case problem != "":
			r.State, problem = control.ShareFailed, "the socket for the relay cannot be opened: "+problem
		case !up:
			problem = "the relay is not there; `sudo nodes-agent status` on the node says why"
		default:
			r.Services, problem = now.Services, now.Problem
			if s.Subnet.Contains(now.Check.Addr()) {
				check := now.Check.String()
				r.State, r.Check = control.ShareWorking, &check
			} else if problem == "" {
				problem = "no service was reached yet"
			}
		}
		if problem != "" {
			r.Problem = &problem
		}
		out = append(out, r)
	}
	return out
}

func (a *agent) used() []control.ReportedUse {
	if a.uses == nil {
		return nil
	}
	return a.uses.Report()
}

// hanging is how long a packet may take on its way through the agent.
const hanging = 10 * time.Second

// live looks whether the packets move and every trial ends in time, and has systemd watch it while there are routes to a shared network. A process that
// hangs keeps its device, and with it the routes: systemd ends it, and then they are gone. Without routes one that hangs harms nobody, and it is only said.
func (a *agent) live(ctx context.Context) {
	last := time.Now()
	for ok, watched := true, false; ctx.Err() == nil; {
		if late := time.Since(last) - a.o.Alive; late > hanging {
			a.o.Log.Warn("the agent stood still", "for", late.Round(time.Second).String())
		}
		last = time.Now()
		now, routed := false, watched // without a mesh it is between two of them, which takes no time
		if works := a.works.Load(); works != nil {
			now, routed = (*works)()
		}
		switch {
		case routed && (now || !watched): // the first time also when it does not work: the time runs from then on
			watched = a.o.Notify(true)
		case !routed && watched:
			watched = !a.o.Notify(false)
		}
		if ok && !now {
			what := "the agent does not work as it has to"
			if watched {
				what += "; if that stays so, systemd starts it again"
			}
			a.o.Log.Error(what)
		}
		ok = now
		select {
		case <-a.routes:
		case <-time.After(a.o.Alive):
		case <-ctx.Done():
			return
		}
	}
}

// UsesOff ends the use of every shared network in the files of an agent that does not run, and says of how many.
func UsesOff(stateDir string, now time.Time) (int, error) {
	var listed []control.Use
	if s, err := Load(stateDir); err == nil {
		if l, err := s.list(); err == nil {
			listed = l.Self.Uses
		}
	}
	return uses.Off(stateDir, listed, now)
}
