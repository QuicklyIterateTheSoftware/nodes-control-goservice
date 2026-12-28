package agent_test

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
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

	start = time.Now()
	p.Must(t, testkit.Admin, "DELETE", "/nodes/api/devices/"+made.ID, nil, nil)
	eventually(t, "the device is out", 10*time.Second, func() bool { return phone.Dial(vip, 443, 250*time.Millisecond) != nil })
	t.Logf("out %s after the removal", time.Since(start))
	eventually(t, "its place is forgotten", 10*time.Second, func() bool { _, err := os.Stat(file); return os.IsNotExist(err) && gate.status().Devices == nil })
}
