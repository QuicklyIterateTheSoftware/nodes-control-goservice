package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// A device that the control service has comes to it through the entrance. The service hears when it was here, a new agent calls it, and
// after its removal it is out within seconds.
func TestTheEntranceForDevices(t *testing.T) {
	p := newPlatform(t, "platform", "laptop")
	p.gateway("platform", "203.0.113.7")
	gate := p.behind(p.box("platform", "10.1.1.1", "203.0.113.7"))
	defer explain(t, gate)
	var cut atomic.Bool // nothing reaches the control service
	var ahead atomic.Int64
	dial, pace := gate.ways.Dial, gate.more
	gate.ways.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if cut.Load() {
			return nil, errors.New("no route to host")
		}
		return dial(ctx, network, address)
	}
	gate.more = func(o *agent.Options) {
		pace(o)
		now := o.Now
		o.Now = func() time.Time { return now().Add(time.Duration(ahead.Load())) }
	}
	gate.join()
	p.Exec(t, "INSERT INTO node_share (node_id, network, subnet, ports, dns, set_at, set_by) SELECT id, 'apps', '"+platformNet+"', '{443}', 'dns:53', now(), 'x' FROM node WHERE target_name = 'platform'")
	gate.on()
	eventually(t, "the agent", 20*time.Second, func() bool { return len(gate.status().Shares) == 1 })
	p.relay(gate).Store(true)
	file := agent.DevicesFile(gate.dir)
	if st := gate.status(); st.Devices != nil {
		t.Errorf("devices without an entrance: %+v", st.Devices)
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("a file of devices without an entrance")
	}

	phone := p.net.NewPhone(t, "phone", netip.MustParseAddr("100.99.0.1"), "198.51.100.9")
	var made, entrance struct{ ID, Address, PublicKey, Endpoint string }
	p.Must(t, testkit.Admin, "POST", "/nodes/api/devices", map[string]any{"name": "phone", "publicKey": phone.Key}, &made)
	vip := &agenttest.Host{Addr: netip.MustParseAddrPort(platformVIP).Addr()}
	p.Must(t, testkit.Admin, "PUT", "/nodes/api/device-entrance", map[string]any{"node": "platform"}, nil)
	p.Must(t, testkit.Admin, "GET", "/nodes/api/devices/"+made.ID+"/connection", nil, &entrance)
	if made.Address != phone.Addr.String() {
		t.Fatalf("%+v", made)
	}
	phone.On(t, entrance.PublicKey, netip.MustParseAddrPort("203.0.113.7:27812"), "10.231.0.0/16")
	eventually(t, "the device at the service", 30*time.Second, func() bool { return phone.Dial(vip, 443, time.Second) == nil })
	seen := func() bool {
		var d struct{ LastSeenAt *time.Time }
		p.Must(t, testkit.Admin, "GET", "/nodes/api/devices/"+made.ID, nil, &d)
		return d.LastSeenAt != nil
	}
	eventually(t, "the service hears of it", 60*time.Second, seen)
	eventually(t, "the status", 60*time.Second, func() bool {
		st := gate.status()
		return st.Devices != nil && *st.Devices == agent.DevicesStatus{Registered: 1, Connected: 1}
	})
	raw, err := os.ReadFile(file)
	if err != nil || !json.Valid(raw) {
		t.Fatalf("%s: %v", raw, err)
	}
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o600 {
		t.Errorf("%s has %s", filepath.Base(file), info.Mode())
	}

	time.Sleep(5 * time.Second) // WireGuard makes one handshake in 5 s
	gate.off()
	gate.on()
	start := time.Now()
	eventually(t, "the device after a new start", 10*time.Second, func() bool { return phone.Dial(vip, 443, 250*time.Millisecond) == nil })
	t.Logf("back %s after the start of the agent", time.Since(start))

	// Without a word of the control service the last list lets devices in for a day, whatever starts again, and then no more.
	comes := func() bool { return phone.Dial(vip, 443, 250*time.Millisecond) == nil }
	gate.off()
	cut.Store(true)
	ahead.Store(int64(23 * time.Hour))
	gate.on()
	eventually(t, "the device within the day", 20*time.Second, comes)
	ahead.Store(int64(25 * time.Hour))
	eventually(t, "the device is out after the day", 45*time.Second, func() bool {
		d := gate.status().Devices
		return !comes() && d != nil && d.Registered == 1 && d.Problem != ""
	})
	if !strings.Contains(gate.log.String(), "NO DEVICE IS LET IN") {
		t.Error("the log does not say it")
	}
	gate.off()
	gate.on()
	for end := time.Now().Add(12 * time.Second); time.Now().Before(end); {
		if comes() {
			t.Fatal("a new start lets the device in")
		}
	}
	cut.Store(false)
	eventually(t, "the device after a word of the service", 60*time.Second, comes)
	eventually(t, "the status", 60*time.Second, func() bool { d := gate.status().Devices; return d != nil && d.Problem == "" })

	start = time.Now()
	p.Must(t, testkit.Admin, "DELETE", "/nodes/api/devices/"+made.ID, nil, nil)
	eventually(t, "the device is out", 10*time.Second, func() bool { return phone.Dial(vip, 443, 250*time.Millisecond) != nil })
	t.Logf("out %s after the removal", time.Since(start))
	eventually(t, "its place is forgotten", 10*time.Second, func() bool { _, err := os.Stat(file); return os.IsNotExist(err) && gate.status().Devices == nil })
}

// The whole way to the network of another node, with the real control service: closed on trial, open while the use is on, closed after it. The device
// has one config all the time, and the entrance's own network.
func TestDevicesReachAnotherNode(t *testing.T) {
	const otherNet, otherVIP = "10.231.16.0/20", "10.231.16.9:443"
	p := newPlatform(t, "platform", "workstation")
	p.gateway("platform", "203.0.113.7")
	gate, far := p.behind(p.box("platform", "10.1.1.1", "203.0.113.7")), p.behind(p.box("workstation", "192.168.1.20", "198.51.100.1"))
	defer explain(t, gate, far)
	dial := gate.ways.Dial
	gate.ways.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == platformVIP { // the kernel of the test knows the routes to one network only, and that is the other one here
			return (&net.Dialer{}).DialContext(ctx, network, p.real)
		}
		return dial(ctx, network, address)
	}
	entranceKey := gate.join().Self.Key
	far.join()
	for node, subnet := range map[string]string{"platform": platformNet, "workstation": otherNet} {
		p.Exec(t, "INSERT INTO node_share (node_id, network, subnet, ports, dns, set_at, set_by) SELECT id, 'apps', '"+subnet+"', '{443}', 'dns:53', now(), 'x' FROM node WHERE target_name = '"+node+"'")
	}
	gate.on()
	far.on()
	eventually(t, "the agents", 20*time.Second, func() bool { return len(gate.status().Shares) == 1 && len(far.status().Shares) == 1 })
	p.relay(gate).Store(true)
	p.relayOf(far, otherNet, otherVIP).Store(true)

	phone := p.net.NewPhone(t, "phone", netip.MustParseAddr("100.99.0.1"), "198.51.100.9")
	p.Must(t, testkit.Admin, "POST", "/nodes/api/devices", map[string]any{"name": "phone", "publicKey": phone.Key}, nil)
	p.Must(t, testkit.Admin, "PUT", "/nodes/api/device-entrance", map[string]any{"node": "platform"}, nil)
	phone.On(t, entranceKey, netip.MustParseAddrPort("203.0.113.7:27812"), "10.231.0.0/16")
	reaches := func(service string) bool {
		return phone.Dial(&agenttest.Host{Addr: netip.MustParseAddrPort(service).Addr()}, 443, 700*time.Millisecond) == nil
	}
	eventually(t, "the device at the entrance's own service", 30*time.Second, func() bool { return reaches(platformVIP) })
	use := func(state string) {
		t.Helper()
		p.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/platform/shares/workstation", map[string]any{"state": state}, nil)
	}
	is := func(state string) func() bool {
		return func() bool { u := gate.status().Uses; return len(u) == 1 && u[0].State == state }
	}
	shut := func(when string) {
		t.Helper()
		for range 3 {
			if reaches(otherVIP) {
				t.Fatalf("%s the device gets there", when)
			}
		}
		if !reaches(platformVIP) && !reaches(platformVIP) {
			t.Errorf("%s the device does not reach the entrance's own service", when)
		}
	}
	shut("without a use")
	eventually(t, "a share that works", 60*time.Second, func() bool { s := far.status().Shares; return len(s) == 1 && s[0].State == "working" })
	eventually(t, "a trial", 60*time.Second, func() bool {
		var out struct {
			Shares []struct {
				Subnet string
				Check  *string
			}
		}
		p.Must(t, testkit.Admin, "GET", "/nodes/api/shares", nil, &out)
		for _, s := range out.Shares {
			if s.Subnet == otherNet && s.Check != nil {
				return true
			}
		}
		return false
	})
	use("trial")
	eventually(t, "a trial that passes", 60*time.Second, func() bool { // as the control service knows it: "on" needs the agent's report
		var out struct {
			Shares []struct {
				Subnet string
				Uses   []useView
			}
		}
		p.Must(t, testkit.Admin, "GET", "/nodes/api/shares", nil, &out)
		for _, s := range out.Shares {
			for _, u := range s.Uses {
				if s.Subnet == otherNet && u.State != nil && *u.State == "passed" {
					return true
				}
			}
		}
		return false
	})
	shut("during the trial")
	use("on")
	eventually(t, "a use that is on", 60*time.Second, is("on"))
	eventually(t, "the device at the other node", 20*time.Second, func() bool { return reaches(otherVIP) })
	if !reaches(platformVIP) {
		t.Error("the device has lost the entrance's own service")
	}

	time.Sleep(5 * time.Second) // WireGuard makes one handshake in 5 s
	gate.off()
	gate.on()
	eventually(t, "the device at the other node after a new start", 60*time.Second, func() bool { return reaches(otherVIP) })

	use("off")
	eventually(t, "the end of the use", 60*time.Second, func() bool { return len(gate.status().Uses) == 0 })
	shut("after the end")
	eventually(t, "the log of its connections", 5*time.Second, func() bool {
		return strings.Contains(gate.log.String(), "a device's connection to another node has ended")
	})
}

// The proxy is there while an admin has it on, waits while something else has its port, and reaches the platform through the shared network.
func TestTheProxyIsSwitched(t *testing.T) {
	p := newPlatform(t, "platform", "laptop")
	p.gateway("platform", "203.0.113.7")
	gate := p.behind(p.box("platform", "10.1.1.1", "203.0.113.7"))
	defer explain(t, gate)
	at := fmt.Sprintf("127.0.0.1:%d", agenttest.FreePort(t))
	var opened atomic.Int64
	pace := gate.more
	gate.more = func(o *agent.Options) {
		pace(o)
		o.Proxy = func() (net.Listener, error) { opened.Add(1); return net.Listen("tcp4", at) }
	}
	gate.join()
	p.Exec(t, "INSERT INTO node_share (node_id, network, subnet, ports, set_at, set_by) SELECT id, 'apps', '"+platformNet+"', '{443}', now(), 'x' FROM node WHERE target_name = 'platform'")
	gate.on()
	eventually(t, "the agent", 20*time.Second, func() bool { return len(gate.status().Shares) == 1 })
	p.relay(gate).Store(true)
	health := func() int {
		res, err := (&http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}).Get("http://" + at + "/healthz")
		if err != nil {
			return 0
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if opened.Load() != 0 || health() != 0 || gate.status().Proxy != nil {
		t.Error("there is a proxy that nobody switched on")
	}
	companion, err := net.Listen("tcp4", at)
	if err != nil {
		t.Fatal(err)
	}
	p.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/platform/proxy", map[string]any{"state": "on"}, nil)
	eventually(t, "it waits for the port", 60*time.Second, func() bool { s := gate.status().Proxy; return s != nil && s.Problem != "" })
	reported := func(want string) func() bool {
		return func() bool {
			var node struct{ Report map[string]json.RawMessage }
			p.Must(t, testkit.Admin, "GET", "/nodes/api/nodes/platform", nil, &node)
			return strings.Contains(string(node.Report["proxy"]), want)
		}
	}
	eventually(t, "the node says that the port is taken", 60*time.Second, reported("address already in use"))
	_ = companion.Close()
	eventually(t, "it has the port", 10*time.Second, func() bool { return health() == 503 }) // no shared network is in use yet
	eventually(t, "a share that works", 60*time.Second, func() bool { s := gate.status().Shares; return len(s) == 1 && s[0].State == "working" })
	p.use("platform", "trial")
	eventually(t, "a trial that passes", 60*time.Second, p.says("platform", "passed"))
	p.use("platform", "on")
	eventually(t, "it is of use", 60*time.Second, func() bool { return health() == 200 })
	eventually(t, "the status", 60*time.Second, func() bool { s := gate.status().Proxy; return s != nil && s.Problem == "" })
	eventually(t, "the node says that it serves", 60*time.Second, reported(`{"problem":null}`))

	p.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/platform/proxy", map[string]any{"state": "off"}, nil)
	eventually(t, "the end of the proxy", 60*time.Second, func() bool { return health() == 0 && gate.status().Proxy == nil })
	eventually(t, "the node has none", 60*time.Second, reported("null"))
}
