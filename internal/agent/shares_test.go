package agent_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/uses"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// kernel has the routes of a box to the shared networks, and its old VPN.
type kernel struct {
	b      *box
	mu     sync.Mutex
	routed bool
	stuck  bool
	old    bool
}

func (k *kernel) set(f func(*kernel)) { k.mu.Lock(); defer k.mu.Unlock(); f(k) }
func (k *kernel) is() (routed, old bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.routed, k.old
}

func (k *kernel) Obstacle(netip.Prefix) error { return nil }
func (k *kernel) Add(netip.Prefix) error      { k.set(func(k *kernel) { k.routed = true }); return nil }
func (k *kernel) Remove(netip.Prefix) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.stuck {
		return errors.New("the kernel does not want to")
	}
	k.routed = false
	return nil
}
func (k *kernel) Reserve(netip.Prefix) string {
	if _, old := k.is(); old {
		return "qits0"
	}
	return ""
}
func (k *kernel) Connect(ctx context.Context, by string, at netip.AddrPort) error {
	routed, old := k.is()
	switch {
	case by == uses.Routed && !routed:
		return uses.ErrOtherWay
	case by == "qits0" && old:
		return nil
	case by == "qits0":
		return errors.New("no route")
	}
	c, err := k.through(ctx, "tcp", at.String())
	if err == nil {
		_ = c.Close()
	}
	return err
}
func (k *kernel) through(ctx context.Context, _, address string) (net.Conn, error) {
	return k.b.host.Net.DialContextTCPAddrPort(ctx, netip.MustParseAddrPort(address))
}

const (
	platformNet = "10.231.0.0/20"
	platformVIP = "10.231.0.5:443" // where newPlatform has the control service
)

// behind gives a box a place where the control service is reached by the old VPN, or by the routes to the shared network.
func (p *platform) behind(b *box) *box {
	p.in(b, true)
	b.ways.Again = time.Second
	b.kernel = &kernel{b: b, old: true}
	dial := b.ways.Dial
	b.ways.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		routed, old := b.kernel.is()
		if address == platformVIP && routed {
			return b.kernel.through(ctx, network, address)
		} else if address == platformVIP && !old {
			return nil, fmt.Errorf("%s: no route to host", address)
		}
		return dial(ctx, network, address)
	}
	b.more = func(o *agent.Options) {
		o.Pace = uses.Pace{Look: 100 * time.Millisecond, Prove: 5 * time.Second, Ask: 500 * time.Millisecond, Check: time.Second, Hold: time.Second, Late: time.Second}
	}
	return b
}

type useView struct {
	Node           struct{ Target string }
	Setting, Trial string
	State, Problem *string
}

func (p *platform) uses(t *testing.T, target string) (u useView) {
	t.Helper()
	var out struct{ Shares []struct{ Uses []useView } }
	p.Must(t, testkit.Admin, "GET", "/nodes/api/shares", nil, &out)
	for _, u := range out.Shares[0].Uses {
		if u.Node.Target == target {
			return u
		}
	}
	return u
}

func (p *platform) says(target, state string) func() bool {
	return func() bool { u := p.uses(p.t, target); return u.State != nil && *u.State == state }
}

func (p *platform) use(target, state string) {
	p.t.Helper()
	p.Must(p.t, testkit.Admin, "PUT", "/nodes/api/nodes/"+target+"/shares/platform", map[string]any{"state": state}, nil)
}

// The control service is in the network that the platform's node shares. Both nodes come to it without the old VPN, also after a start of
// everything at once.
func TestTheServiceInASharedNetwork(t *testing.T) {
	p := newPlatform(t, "platform", "laptop")
	p.gateway("platform", "203.0.113.7")
	gate, laptop := p.behind(p.box("platform", "10.1.1.1", "203.0.113.7")), p.behind(p.box("laptop", "192.168.1.20", "198.51.100.1"))
	defer explain(t, gate, laptop)
	pace := gate.more
	gate.more = func(o *agent.Options) {
		pace(o)
		o.Shared = func() agent.Shared { return agent.Shared{Services: 1, Check: netip.MustParseAddrPort(platformVIP)} }
	}
	gate.join()
	laptop.join()
	p.Exec(t, "INSERT INTO node_share (node_id, network, subnet, ports, set_at, set_by) SELECT id, 'apps', '"+platformNet+"', '{443}', now(), 'x' FROM node WHERE target_name = 'platform'")
	gate.on()
	laptop.on()
	eventually(t, "the socket for the relay", 20*time.Second, func() bool {
		st := gate.status()
		return len(st.Shares) == 1 && st.Shares[0].State == "waiting" && *st.Shares[0].Problem == "the relay does not run yet"
	})

	// The relay is there, and behind it something that takes connections and is not the control service.
	relay, leave := agenttest.NewRelay(t, agent.RelaySocket(gate.dir), netip.MustParseAddrPort(platformVIP).Addr())
	var real atomic.Bool
	l := relay.Listen(t, 443)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if !real.Load() {
				_ = c.Close()
				continue
			}
			go func() {
				defer c.Close()
				s, err := net.Dial("tcp", p.real)
				if err != nil {
					return
				}
				defer s.Close()
				go func() { _, _ = io.Copy(s, c); _ = s.Close() }()
				_, _ = io.Copy(c, s)
			}()
		}
	}()
	eventually(t, "a share that works", 60*time.Second, func() bool {
		var out struct {
			Shares []struct{ State, Check *string }
		}
		p.Must(t, testkit.Admin, "GET", "/nodes/api/shares", nil, &out)
		return out.Shares[0].State != nil && *out.Shares[0].State == "working" && *out.Shares[0].Check == platformVIP
	})

	// The laptop still reaches the service by the old VPN and through the platform's agent. Neither says anything about the new way.
	p.use("laptop", "trial")
	eventually(t, "a trial that fails", 60*time.Second, p.says("laptop", "failed"))
	if u := p.uses(t, "laptop"); u.Problem == nil || !strings.Contains(*u.Problem, "over the new way") {
		t.Errorf("%+v", u)
	}
	if routed, _ := laptop.kernel.is(); routed {
		t.Error("the routes stay")
	}
	real.Store(true)
	for _, b := range []*box{laptop, gate} {
		p.use(b.name, "trial")
		eventually(t, "a trial that passes", 60*time.Second, p.says(b.name, "passed"))
		p.use(b.name, "on")
		eventually(t, "a use that is on", 60*time.Second, p.says(b.name, "on"))
	}

	// Without the old VPN everything starts at once, from the disks. The tunnels need no service, and it is behind them.
	for _, b := range []*box{laptop, gate} {
		b.off()
		b.kernel.set(func(k *kernel) { k.old = false })
	}
	leave()
	laptop.on()
	gate.on()
	eventually(t, "the socket", 10*time.Second, func() bool {
		c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: agent.RelaySocket(gate.dir), Net: "unixpacket"})
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
	relay.Relay(t, agent.RelaySocket(gate.dir))
	for _, b := range []*box{laptop, gate} {
		eventually(t, b.name+" reaches the service by its own way", 60*time.Second, func() bool {
			st := b.status()
			return st.Service == "ok" && st.Via == "" && len(st.Uses) == 1 && st.Uses[0].State == "on"
		})
	}
	noSecrets(t, laptop)

	p.use("laptop", "off")
	eventually(t, "the end of the use", 20*time.Second, func() bool { routed, _ := laptop.kernel.is(); return !routed && len(laptop.status().Uses) == 0 })
}

// systemd hears of an agent only while it does what it has to.
func TestTheWatchdog(t *testing.T) {
	p := newPlatform(t, "platform", "laptop")
	b := p.behind(p.box("laptop", "192.168.1.20", "198.51.100.1"))
	defer explain(t, b)
	var fed atomic.Int64
	pace := b.more
	b.more = func(o *agent.Options) {
		pace(o)
		o.Alive = 50 * time.Millisecond
		o.Notify = func(s string) {
			if s != "WATCHDOG=1" {
				t.Error(s)
			}
			fed.Add(1)
		}
	}
	b.join()
	b.on()
	eventually(t, "it is fed", 10*time.Second, func() bool { return fed.Load() > 10 })
	b.off()
	before := fed.Load()
	time.Sleep(300 * time.Millisecond)
	if fed.Load() != before {
		t.Error("an agent that has ended still says that it works")
	}
}
