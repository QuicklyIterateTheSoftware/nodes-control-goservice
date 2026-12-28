package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/surroundings"
)

// look is this machine; tests have another one.
var look surroundings.Machine

const (
	undo = "To take the agent off again: sudo nodes-agent uninstall"
	// most is how many changes are shown; the files have all.
	most = 10
)

// comparison is of the machine before a join and after it.
type comparison struct {
	before surroundings.Snapshot
	end    func() []time.Time // of the watch, nil without one
	old    bool               // the control service is reached through the old tunnel
}

// begin asks whether the control service is there, and then takes the first look. Nothing has changed until here.
func begin(ctx context.Context, url string) (*comparison, error) {
	c := &comparison{}
	if strings.HasPrefix(url, "https://") { // agent.Join refuses any other
		asking := client
		if asking == nil {
			asking = agent.HTTPClient()
		}
		status, old, err := surroundings.Ready(ctx, asking, url, 10*time.Second)
		switch {
		case err != nil:
			err = fmt.Errorf("the control service does not answer: %w\nNothing was changed", err)
			if state := look.Old(); state != "" && state != "active" {
				err = fmt.Errorf("%w. The old tunnel does not run here (%s), and the way to it may be through that: `sudo systemctl start %s`", err, state, surroundings.OldTunnel)
			}
			return nil, err
		case status >= 500:
			return nil, errors.New("the control service is not ready. Nothing was changed. Run the line again in a minute")
		case status == http.StatusOK && look.Old() != "":
			c.old, c.end = old, surroundings.Watch(asking, url)
		}
	}
	c.before = look.Look()
	return c, nil
}

// stop ends the watch.
func (c *comparison) stop() (missed []time.Time) {
	if c.end != nil {
		missed = c.end()
		c.end = nil
	}
	return missed
}

func looks(s service.Service) (before, after string) {
	return filepath.Join(s.StateDir(), "machine-before.txt"), filepath.Join(s.StateDir(), "machine-after.txt")
}

// keep writes the first look down, where the uninstallation removes it.
func (c *comparison) keep(s service.Service) error {
	file, _ := looks(s)
	return statefile.Write(file, c.before.Text())
}

// tell says what changed on the machine besides the agent.
func (c *comparison) tell(out io.Writer, s service.Service) {
	watched := c.end != nil
	missed := c.stop()
	now := look.Look()
	changes, docker := surroundings.Changes(c.before, now)
	if len(changes) == 0 {
		fmt.Fprint(out, "Nothing else on this machine changed.")
		if docker > 0 {
			fmt.Fprint(out, " (Only Docker did something of its own meanwhile.)")
		}
		fmt.Fprintln(out)
		if unseen := now.Unseen(); len(unseen) > 0 {
			fmt.Fprintf(out, "But this could not be looked at: %s.\n", strings.Join(unseen, ", "))
		}
	} else {
		fmt.Fprintln(out, "SOMETHING ELSE ON THIS MACHINE CHANGED during the join. Another program may have done it:")
		for _, line := range changes[:min(len(changes), most)] {
			fmt.Fprintln(out, "  "+line)
		}
		if more := len(changes) - most; more > 0 {
			fmt.Fprintf(out, "  ... and %d more\n", more)
		}
		if s.Installed() {
			before, after := looks(s)
			if statefile.Write(after, now.Text()) == nil {
				fmt.Fprintf(out, "To see all of it: sudo diff %s %s\n", before, after)
			}
			fmt.Fprintln(out, undo)
		}
	}
	way := "The way to the control service"
	if c.old {
		way = "The old tunnel"
	}
	switch {
	case len(missed) > 1: // one can be anything
		fmt.Fprintf(out, "%s WAS INTERRUPTED: %d questions without an answer, the first at %s.\n", strings.ToUpper(way), len(missed), missed[0].Format(time.TimeOnly))
		if s.Installed() && len(changes) == 0 {
			fmt.Fprintln(out, undo)
		}
	case watched && c.old:
		fmt.Fprintln(out, "The old tunnel worked all the time.")
	}
	advise(out, s)
}

// advise says what of this machine can stand in the way of the agent. It reports whether that is a fault.
func advise(out io.Writer, s service.Service) (fault bool) {
	if !s.Installed() {
		return false
	}
	if state := look.NetworkManager(); state != "" {
		fmt.Fprintf(out, "NETWORKMANAGER CAN TAKE THE ADDRESS OF nodes0 AWAY (%s). Until the next restart this stops it: sudo nmcli device set nodes0 managed no\n", state)
		fault = true
	}
	if state, err := agent.Load(s.StateDir()); err == nil && !s.WSL2 && look.Blocks(state.Port) {
		fmt.Fprintf(out, "ufw is on: others can call this machine only after: sudo ufw allow %d/udp\n", state.Port)
	}
	if look.BlocksForward() {
		fmt.Fprintf(out, "ufw is on: other nodes reach the control service through this machine only after: sudo ufw allow in on nodes0 to any port %d proto tcp\n", control.ForwardPort)
	}
	return fault
}

// named says which node this machine is now, and warns when it looks like the wrong machine. The hostname alone says
// little: a machine may have another name in qits-system.
func named(list *control.List, before string) (says, warning string) {
	host, name := look.Hostname(), list.Self.Name
	if name == "" { // the target's name makes none
		name = list.Self.Addr.String()
	}
	says = fmt.Sprintf("This machine (%s) is now the node %s, %s.", host, name, list.Self.Addr)
	why := ""
	for _, p := range list.Peers {
		if strings.EqualFold(p.Name, host) && !strings.EqualFold(name, host) {
			why = "there is another node that is called " + p.Name + ", as this machine is"
		}
	}
	if before != "" && before != name {
		why = "it was the node " + before + " until now"
	}
	if why != "" {
		warning = "IS THIS THE RIGHT MACHINE? It is the node " + name + " now, but " + why + ".\n" +
			"If the line was for another machine: sudo nodes-agent uninstall, and then `qits nodes invite` for each of the two."
	}
	return says, warning
}

// nodeName is the node that a machine is, "" when it is none.
func nodeName(s service.Service) string {
	state, err := agent.Load(s.StateDir())
	if err != nil {
		return ""
	}
	return state.Name()
}

// surrounded shows how the agent and the machine get along, for `status`. It reports whether all is well.
func surrounded(out io.Writer, s service.Service, st *agent.Status) bool {
	well := true
	line := func(ok bool, name, good, bad string) {
		if !ok {
			good, well = bad, false
		}
		fmt.Fprintf(out, "  %-24s %s\n", name, good)
	}
	fmt.Fprintln(out, "this machine:")
	line(look.Has(st.Address), "nodes0", "has "+st.Address, "HAS NOT ITS ADDRESS "+st.Address)
	unit := look.Unit(service.Unit, "UnitFileState", "MemoryPeak", "MemoryMax")
	line(unit["UnitFileState"] == "enabled", "after a restart", "the agent starts by itself", "THE AGENT DOES NOT START: sudo systemctl enable nodes-agent")
	if peak, limit := mib(unit["MemoryPeak"]), mib(unit["MemoryMax"]); peak != "" && limit != "" {
		line(true, "memory", "at most "+peak+" so far, of "+limit, "")
	}
	switch state := look.Old(); state {
	case "":
	case "active":
		good := "runs"
		var err error
		controlURL := ""
		ctrl, e := agent.LoadControl(s.ControlFile())
		switch {
		case e == nil:
			controlURL = ctrl.URL
		case errors.Is(e, fs.ErrNotExist):
			if own, e := agent.Load(s.StateDir()); e == nil {
				controlURL = own.URL
			}
		default:
			err = e
		}
		if controlURL != "" {
			asking := client
			if asking == nil {
				asking = agent.HTTPClient()
			}
			var through bool
			if _, through, err = surroundings.Ready(context.Background(), asking, controlURL, 10*time.Second); through && err == nil {
				good = "works: the control service answers through it"
			}
		}
		line(err == nil, "old tunnel", good, "RUNS, BUT THE CONTROL SERVICE DOES NOT ANSWER")
	default:
		line(false, "old tunnel", "", "DOES NOT RUN ("+state+"): sudo systemctl restart "+surroundings.OldTunnel)
	}
	return !advise(out, s) && well
}

// mib is a number of bytes of systemd, or "" for none.
func mib(bytes string) string {
	n, err := strconv.ParseUint(bytes, 10, 63)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d MiB", (n+1<<20-1)>>20)
}
