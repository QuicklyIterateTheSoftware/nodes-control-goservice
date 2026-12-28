package endtoend

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const (
	subnetsPath = "/nodes/api/subnets"
	free        = "172.16.0.0/20" // a subnet that nobody has
	// itsInit is the whole request to Docker for that one.
	itsInit = `{"ListenAddr":"127.0.0.1:2377","AdvertiseAddr":"127.0.0.1","DefaultAddrPool":["172.16.0.0/20"],"SubnetSize":24}`
)

// subnetsOf are the subnets of a node as a consumer sees them.
type subnetsOf struct {
	Node       struct{ Target string }
	State      string
	SwarmState *string
	Swarm      *struct {
		ID, Role    string
		Subnets     []string
		NetworkSize *int
	}
	Networks []struct {
		Name, Scope string
		Subnets     []string
	}
	LocalNetworks    []struct{ Interface, Subnet string }
	Setting          *struct{ Subnet string }
	SettingConflicts []conflict
	Switch           *struct {
		ID, Subnet, State string
		Problem           *string
	}
}

type use struct {
	Kind, Subnet string
	Nodes        []struct{ Target string }
}

func (u use) String() string {
	var nodes []string
	for _, n := range u.Nodes {
		nodes = append(nodes, n.Target)
	}
	return u.Kind + " " + u.Subnet + " of " + strings.Join(nodes, ",")
}

type conflict struct{ First, Second use }

func (w *world) subnets() (all struct {
	Nodes     []subnetsOf
	Conflicts []conflict
}) {
	w.t.Helper()
	w.ask(200, "GET", subnetsPath, nil, &all)
	return all
}

func (n *node) subnets() subnetsOf {
	n.w.t.Helper()
	for _, s := range n.w.subnets().Nodes {
		if s.Node.Target == n.name {
			return s
		}
	}
	n.w.t.Fatalf("%s is not among the subnets", n.name)
	return subnetsOf{}
}

// current waits until everything is known of the nodes.
func (w *world) current(nodes ...*node) {
	w.t.Helper()
	for _, n := range nodes {
		w.until("the subnets of "+n.name+" are known", func() bool { return n.subnets().State == "current" })
	}
}

func (n *node) swarmPath() string { return "/nodes/api/nodes/" + n.name + "/swarm" }

// wants sets the subnet for a swarm.
func (n *node) wants(subnet string) (s subnetsOf) {
	n.w.t.Helper()
	n.w.ask(200, "PUT", n.swarmPath()+"-subnet", map[string]any{"subnet": subnet, "networkSize": 24}, &s)
	return s
}

// switches asks for the switch, and gives its id.
func (n *node) switches() string {
	n.w.t.Helper()
	var s subnetsOf
	if n.w.ask(202, "POST", n.swarmPath(), nil, &s); s.Switch == nil || s.Switch.State != "requested" || s.Switch.Subnet != free {
		n.w.t.Fatalf("%+v", s)
	}
	return s.Switch.ID
}

// ends waits for the end of a switch, which has to be this one, and gives the problem.
func (n *node) ends(id, state string) string {
	n.w.t.Helper()
	var s subnetsOf
	n.w.until("the switch of "+n.name+" ends", func() bool {
		s = n.subnets()
		return s.Switch != nil && s.Switch.ID == id && s.Switch.State != "requested" && s.Switch.State != "running"
	})
	if s.Switch.State != state {
		n.w.t.Fatalf("the switch is %s: %s", s.Switch.State, text(s.Switch.Problem))
	}
	return text(s.Switch.Problem)
}

// isSwarm waits until the node is the manager of a swarm with the free subnet.
func (n *node) isSwarm() {
	n.w.t.Helper()
	n.w.until(n.name+" manages its swarm", func() bool {
		s := n.subnets().Swarm
		return s != nil && s.Role == "manager" && slices.Equal(s.Subnets, []string{free}) && s.NetworkSize != nil && *s.NetworkSize == 24
	})
}

func (n *node) inits(want int) {
	n.w.t.Helper()
	all := n.d.Inits()
	if len(all) != want {
		n.w.t.Errorf("%s: %d inits, not %d: %s", n.name, len(all), want, all)
	}
	for _, body := range all {
		if string(body) != itsInit {
			n.w.t.Errorf("%s: Docker was asked for %s", n.name, body)
		}
	}
}

func TestTheSubnetsOfAllNodes(t *testing.T) {
	w := newWorld(t, "alpha", "beta", "gamma")
	alpha, beta, gamma := w.join("alpha", 4000, aManager), w.join("beta", 4000, aManager), w.join("gamma", 4000)
	w.current(alpha, beta, gamma)
	w.until("both swarms are known", func() bool { return len(w.swarms()) == 2 && len(w.subnets().Conflicts) > 0 })
	for _, n := range w.nodes {
		s := n.subnets()
		if len(s.LocalNetworks) != 1 || s.LocalNetworks[0].Interface != "eth0" || s.LocalNetworks[0].Subnet != n.local {
			t.Errorf("%s: %+v", n.name, s.LocalNetworks)
		}
		var networks []string
		for _, one := range s.Networks {
			networks = append(networks, fmt.Sprint(one.Name, " ", one.Scope, " ", one.Subnets))
		}
		want := []string{"bridge local [172.17.0.0/16]", "docker_gwbridge local [172.18.0.0/16]", "host local []", "ingress swarm [10.0.1.0/24]", "none local []"}
		if n == gamma {
			want = []string{want[0], want[2], want[4]}
		}
		if !slices.Equal(networks, want) {
			t.Errorf("%s: %q", n.name, networks)
		}
		if n == gamma {
			if s.Swarm != nil || text(s.SwarmState) != "inactive" {
				t.Errorf("%+v", s)
			}
		} else if s.Swarm == nil || text(s.SwarmState) != "active" || !slices.Equal(s.Swarm.Subnets, []string{"10.0.0.0/8"}) {
			t.Errorf("%s: %+v", n.name, s)
		}
	}
	if c := w.subnets().Conflicts; len(c) != 1 || c[0].First.String() != "swarm 10.0.0.0/8 of alpha" || c[0].Second.String() != "swarm 10.0.0.0/8 of beta" {
		t.Errorf("%v", c)
	}
}

func TestANodeBecomesASwarm(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	alpha, beta := w.join("alpha", 8000, withImages), w.join("beta", 4000, aManager)
	w.current(alpha, beta)
	w.until("the other swarm is known", func() bool { return len(w.swarms()) == 1 })
	w.refused(409, "no-subnet", "POST", alpha.swarmPath(), nil)
	if s := alpha.wants(free); s.Setting == nil || s.Setting.Subnet != free || len(s.SettingConflicts) != 0 {
		t.Errorf("%+v", s)
	}
	alpha.ends(alpha.switches(), "done")
	alpha.isSwarm()
	alpha.inits(1)
	beta.inits(0)
	w.refused(409, "in-swarm", "PUT", alpha.swarmPath()+"-subnet", map[string]any{"subnet": "172.16.16.0/20"})
	w.refused(409, "in-swarm", "POST", alpha.swarmPath(), nil)
	w.until("the new swarm has its manager", func() bool {
		return slices.ContainsFunc(w.swarms(), func(s swarmView) bool {
			return s.ID == alpha.subnets().Swarm.ID && s.ActingManager != nil && s.ActingManager.Target == "alpha"
		})
	})
	if c := w.subnets().Conflicts; len(c) != 0 {
		t.Errorf("%v", c)
	}

	w.runs(one, definition(web, "app:1", "1"))
	if tasks := alpha.running(web); len(tasks) != 1 {
		t.Errorf("%q", tasks)
	}
	// The agent begins again, with a list that may still be of the time of the switch.
	alpha.stop()
	alpha.start()
	alpha.looksAgain(2, time.Minute)
	alpha.inits(1)
}

func TestASwitchThatIsRefused(t *testing.T) {
	w := newWorld(t, "alpha", "beta", "gamma")
	alpha, beta, gamma := w.join("alpha", 4000), w.join("beta", 4000), w.join("gamma", 4000, aManager)
	w.current(alpha, beta, gamma)
	w.until("the swarm is known", func() bool { return len(w.swarms()) == 1 })
	for subnet, with := range map[string]string{"10.5.0.0/16": "swarm 10.0.0.0/8 of gamma", beta.local: "local-network " + beta.local + " of beta", "172.17.0.0/20": "network 172.17.0.0/16 of alpha"} {
		has := func(all []conflict) bool {
			return slices.ContainsFunc(all, func(c conflict) bool {
				return c.First.String() == "setting "+subnet+" of alpha" && c.Second.String() == with
			})
		}
		var s subnetsOf
		w.ask(200, "PUT", alpha.swarmPath()+"-subnet", map[string]any{"subnet": subnet, "networkSize": 28}, &s)
		if !has(s.SettingConflicts) {
			t.Errorf("%s: %v", subnet, s.SettingConflicts)
		}
		var problem struct {
			Code, Message string
			Conflicts     []conflict
		}
		w.ask(409, "POST", alpha.swarmPath(), nil, &problem)
		theirs := strings.Fields(with)
		if problem.Code != "subnet-conflict" || !has(problem.Conflicts) {
			t.Errorf("%+v", problem)
		}
		for _, word := range []string{subnet, "alpha", theirs[1], theirs[3]} {
			if !strings.Contains(problem.Message, word) {
				t.Errorf("no %s in %q", word, problem.Message)
			}
		}
	}
	w.refused(409, "in-swarm", "PUT", gamma.swarmPath()+"-subnet", map[string]any{"subnet": free})
	w.refused(409, "in-swarm", "POST", gamma.swarmPath(), nil)

	// Nobody knows what a node uses whose agent does not call.
	alpha.wants(free)
	beta.wants("172.16.16.0/20")
	beta.stop()
	alpha.stop()
	gamma.stop()
	w.later(2 * time.Minute)
	alpha.start()
	gamma.start()
	w.current(alpha, gamma)
	w.refused(503, "node-away", "POST", beta.swarmPath(), nil)
	var problem struct{ Code, Message string }
	if w.ask(409, "POST", alpha.swarmPath(), nil, &problem); problem.Code != "subnets-unknown" || !strings.Contains(problem.Message, "beta") || strings.Contains(problem.Message, "gamma") {
		t.Errorf("%+v", problem)
	}
	for _, n := range w.nodes {
		n.inits(0)
	}
	beta.start()
	w.current(alpha, beta, gamma)
	alpha.ends(alpha.switches(), "done")
	alpha.inits(1)
}

func TestAnInitThatFails(t *testing.T) {
	const words = "error creating vxlan interface: operation not supported"
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 4000)
	w.current(alpha)
	alpha.wants(free)
	alpha.d.FailInit(enginetest.InitFault{Status: 500, Message: "failed to create the ingress network:\n" + words})
	first := alpha.switches()
	if p := alpha.ends(first, "failed"); !strings.Contains(p, "failed to create the ingress network: "+words) {
		t.Error(p)
	}
	alpha.stop()
	alpha.start()
	w.current(alpha)
	alpha.inits(1)

	second := alpha.switches()
	if second == first {
		t.Error("it has the same id")
	}
	alpha.ends(second, "done")
	alpha.isSwarm()
	alpha.inits(2)
}

// begins asks for a switch, and waits until Docker works on it. go on lets Docker go on.
func (n *node) begins(fault enginetest.InitFault) (id string, goOn func()) {
	n.w.t.Helper()
	hold := make(chan struct{})
	fault.Hold = hold
	n.d.FailInit(fault)
	id = n.switches()
	n.w.until("Docker has begun", func() bool { return len(n.d.Inits()) == 1 })
	return id, func() { close(hold) }
}

func TestTheAgentEndsDuringASwitch(t *testing.T) {
	prepared := func(t *testing.T) (*world, *node) {
		w := newWorld(t, "alpha")
		alpha := w.join("alpha", 4000)
		w.current(alpha)
		alpha.wants(free)
		return w, alpha
	}
	t.Run("before it hears of it", func(t *testing.T) {
		_, alpha := prepared(t)
		alpha.stop()
		id := alpha.switches()
		alpha.inits(0)
		alpha.start()
		alpha.ends(id, "done")
		alpha.isSwarm()
		alpha.inits(1)
	})
	t.Run("while Docker works", func(t *testing.T) {
		w, alpha := prepared(t)
		id, goOn := alpha.begins(enginetest.InitFault{})
		w.until("it is running", func() bool { return alpha.subnets().Switch.State == "running" })
		alpha.stop()
		w.refused(409, "switch-running", "POST", alpha.swarmPath(), nil)
		alpha.start()
		w.until("it says that Docker still works", func() bool { return text(alpha.subnets().SwarmState) == "pending" })
		w.refused(409, "in-swarm", "POST", alpha.swarmPath(), nil) // of the two reasons this one comes first
		goOn()
		alpha.ends(id, "done")
		alpha.isSwarm()
		alpha.inits(1)
	})
	t.Run("and Docker fails meanwhile", func(t *testing.T) {
		_, alpha := prepared(t)
		id, goOn := alpha.begins(enginetest.InitFault{Status: 500, Message: "no"})
		alpha.stop()
		goOn()
		alpha.start()
		if p := alpha.ends(id, "failed"); !strings.Contains(p, "interrupted") {
			t.Error(p)
		}
		alpha.inits(1)
		again := alpha.switches()
		alpha.ends(again, "done")
		alpha.inits(2)
	})
	t.Run("and nobody hears of the end", func(t *testing.T) {
		w, alpha := prepared(t)
		id, goOn := alpha.begins(enginetest.InitFault{})
		alpha.line.cut()
		goOn()
		w.until("Docker is done", func() bool { return strings.Contains(alpha.log.String(), "the new swarm is there") })
		alpha.stop()
		alpha.start() // with the saved list, which still wants it
		alpha.line.mend()
		alpha.ends(id, "done")
		alpha.isSwarm()
		alpha.inits(1)
	})
}
