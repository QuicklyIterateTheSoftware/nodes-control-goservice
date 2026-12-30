package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/uses"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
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

// relay runs the relay itself beside an agent, for as long as the test does. At the address of the control service it reaches something else until real is true.
func (p *platform) relay(b *box) (real *atomic.Bool) { return p.relayOf(b, platformNet, platformVIP) }

// relayOf is relay for a network with one service.
func (p *platform) relayOf(b *box, subnet, service string) (real *atomic.Bool) {
	p.t.Helper()
	real = &atomic.Bool{}
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		p.t.Fatal(err)
	}
	go func() {
		for {
			c, err := other.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	dir, vip := p.t.TempDir(), netip.MustParseAddrPort(service)
	share, _ := json.Marshal(wire.Share{Subnet: netip.MustParsePrefix(subnet), Ports: []uint16{443}, Services: []netip.Addr{vip.Addr()}})
	if err := os.WriteFile(filepath.Join(dir, wire.ShareFile), share, 0o600); err != nil {
		p.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() {
		ended <- relay.Run(ctx, relay.Options{
			SocketDir: filepath.Dir(agent.RelaySocket(b.dir)), ShareDir: dir, StatusDir: dir, Log: slog.New(slog.DiscardHandler),
			Pressure: func() bool { return false }, Test: time.Second, TestFirst: 100 * time.Millisecond,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				to := other.Addr().String()
				if address != service {
					return nil, errors.New("another address")
				} else if real.Load() {
					to = p.real
				}
				return (&net.Dialer{}).DialContext(ctx, network, to)
			},
		})
	}()
	p.t.Cleanup(func() {
		cancel()
		_ = other.Close()
		if err := <-ended; err != nil {
			p.t.Error(err)
		}
	})
	return real
}

// The control service is in the network that the platform's node shares. Both nodes come to it without the old VPN, also after a start of
// everything at once.
func TestTheServiceInASharedNetwork(t *testing.T) {
	p := newPlatform(t, "platform", "laptop")
	p.gateway("platform", "203.0.113.7")
	gate, laptop := p.behind(p.box("platform", "10.1.1.1", "203.0.113.7")), p.behind(p.box("laptop", "192.168.1.20", "198.51.100.1"))
	defer explain(t, gate, laptop)
	// systemd watches the laptop's agent only while it has the routes: nil until it was asked for the first time.
	var watch atomic.Pointer[bool]
	pace := laptop.more
	laptop.more = func(o *agent.Options) {
		pace(o)
		o.Alive = 50 * time.Millisecond
		o.Notify = func(on bool) bool { watch.Store(&on); return true }
	}
	gate.join()
	laptop.join()
	p.Exec(t, "INSERT INTO node_share (node_id, network, subnet, ports, set_at, set_by) SELECT id, 'apps', '"+platformNet+"', '{443}', now(), 'x' FROM node WHERE target_name = 'platform'")
	gate.on()
	laptop.on()
	eventually(t, "the socket for the relay", 20*time.Second, func() bool {
		st := gate.status()
		return len(st.Shares) == 1 && st.Shares[0].State == "waiting" && *st.Shares[0].Problem == "the relay is not there; `sudo nodes-agent status` on the node says why"
	})

	// The relay is there, and behind it something that takes connections and is not the control service.
	real := p.relay(gate)
	eventually(t, "a share that works", 60*time.Second, func() bool {
		var out struct {
			Shares []struct{ State, Check *string }
		}
		p.Must(t, testkit.Admin, "GET", "/nodes/api/shares", nil, &out)
		return out.Shares[0].State != nil && *out.Shares[0].State == "working" && *out.Shares[0].Check == platformVIP
	})

	if watch.Load() != nil {
		t.Error("the watchdog is on without routes")
	}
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
	laptop.on()
	gate.on()
	for _, b := range []*box{laptop, gate} {
		eventually(t, b.name+" reaches the service by its own way", 60*time.Second, func() bool {
			st := b.status()
			return st.Service == "ok" && st.Via == "" && len(st.Uses) == 1 && st.Uses[0].State == "on"
		})
	}
	noSecrets(t, laptop)
	if on := watch.Load(); on == nil || !*on {
		t.Error("the watchdog is off with routes")
	}

	p.use("laptop", "off")
	// Each list and each status waits for the disk, which takes seconds when others write as well.
	eventually(t, "the end of the use", 60*time.Second, func() bool { routed, _ := laptop.kernel.is(); return !routed && len(laptop.status().Uses) == 0 })
	eventually(t, "the end of the watch", 10*time.Second, func() bool { return !*watch.Load() })
}
