package agent_test

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

func (p *place) called(address string) bool {
	_, ok := p.seen.LoadAndDelete(address)
	return ok
}

// A node that joined through the old tunnel goes on without it, over the public address, and goes back when it can.
func TestANodeLosesTheWayItJoinedBy(t *testing.T) {
	p := newPlace(t, "laptop", "nas")
	laptop := p.box("laptop", "192.168.1.20", "198.51.100.1")
	laptop.join() // at the private address
	laptop.on()
	eventually(t, "the first contact", 20*time.Second, func() bool { return laptop.status().Service == "ok" })
	if p.called(outside) || laptop.status().URL != service {
		t.Errorf("it uses %s although the private address works", laptop.status().URL)
	}
	laptop.off()

	// It starts again without the tunnel, with nothing but its state.
	p.noTunnel.Store(true)
	laptop.on()
	eventually(t, "contact over the public address", 20*time.Second, func() bool {
		st := laptop.status()
		return st.Service == "ok" && st.URL == outside
	})
	nas := p.box("nas", "192.168.1.5", "198.51.100.1")
	nas.join()
	eventually(t, "a change over the public address", 20*time.Second, func() bool { return len(laptop.status().Names) == 2 })
	eventually(t, "a report over the public address", 40*time.Second, func() bool {
		var n int
		err := p.Pool.QueryRow(t.Context(), "SELECT count(*) FROM node WHERE reported_at IS NOT NULL").Scan(&n)
		return err == nil && n == 1
	})
	if laptop.log.String() == "" || strings.Contains(laptop.log.String(), "does not answer") {
		t.Errorf("a change of the address is no failure:\n%s", laptop.log)
	}

	p.noTunnel.Store(false)
	port := 80
	eventually(t, "the private address again", 40*time.Second, func() bool {
		port++ // a change ends the wait there
		p.ports("nas", fmt.Sprintf(`{"protocol":"tcp","port":%d}`, port))
		time.Sleep(time.Second)
		return laptop.status().URL == service
	})

	// Without either it is down, and says why.
	p.noTunnel.Store(true)
	p.noIngress.Store(true)
	laptop.off()
	laptop.on()
	eventually(t, "both are down", 20*time.Second, func() bool {
		s := laptop.status().Service
		return strings.Contains(s, "i/o timeout") && strings.Contains(s, "503")
	})
	p.noIngress.Store(false)
	eventually(t, "contact again", 30*time.Second, func() bool { return laptop.status().Service == "ok" })
}

// A machine without any tunnel joins and runs at the public address.
func TestAMachineWithoutATunnel(t *testing.T) {
	p := newPlace(t, "laptop")
	p.noTunnel.Store(true)
	b := p.box("laptop", "192.168.1.20", "198.51.100.1")
	token := p.Token(t, "laptop")
	if _, err := agent.Join(t.Context(), agent.Joining{StateDir: b.dir, URL: outside, Token: token, HTTP: p.http()}); err != nil {
		t.Fatal(err)
	}
	if p.called(service) {
		t.Error("the token went to the private address, too, although the public one answers")
	}
	if _, err := agent.Join(t.Context(), agent.Joining{StateDir: b.dir, URL: outside, Token: "qits_node_" + strings.Repeat("x", 43), HTTP: p.http()}); !control.Is(err, 403, control.TokenRefused) || p.called(service) {
		t.Errorf("a refusal is an answer: %v", err)
	}
	// A line with the private address works as well: with the same token, and the same keys.
	if _, err := agent.Join(t.Context(), agent.Joining{StateDir: b.dir, URL: service, Token: token, HTTP: p.http()}); err != nil {
		t.Error(err)
	}
}

// The addresses of an older agent's state are those of its URL.
func TestTheStateOfAnOlderAgent(t *testing.T) {
	p := newPlace(t, "laptop")
	b := p.box("laptop", "192.168.1.20", "198.51.100.1")
	b.join()
	raw, err := os.ReadFile(agent.File(b.dir))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	_ = json.Unmarshal(raw, &state)
	delete(state, "hosts")
	state["addresses"] = []string{"10.0.0.9"}
	raw, _ = json.Marshal(state)
	if err := os.WriteFile(agent.File(b.dir), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := agent.Load(b.dir)
	if err != nil || len(s.Hosts) != 1 || len(s.Hosts[strings.TrimPrefix(service, "https://")]) != 1 || s.Addresses != nil {
		t.Errorf("%v %v, %v", s.Hosts, s.Addresses, err)
	}
}
