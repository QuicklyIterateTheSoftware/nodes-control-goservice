package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
)

func TestTheCommands(t *testing.T) {
	root := t.TempDir()
	s := service.Service{Root: root, Systemctl: func(...string) error { return nil }}
	call := func(in string, args ...string) (int, string) {
		var out bytes.Buffer
		code := run(args, strings.NewReader(in), &out, &out, s)
		return code, out.String()
	}
	for _, args := range [][]string{{}, {"dance"}, {"run", "now"}, {"join", "qits_node_x"}, {"status", "--url", "x"}, {"use"}, {"use", "on"}, {"use", "off", "x"}} {
		if code, out := call("", args...); code != 2 || !strings.Contains(out, "nodes-agent join --url") {
			t.Errorf("%q: %d %s", args, code, out)
		}
	}
	if code, out := call("", "version"); code != 0 || out != "dev\n" {
		t.Errorf("%d %s", code, out)
	}
	if code, out := call("", "unit"); code != 0 || !strings.Contains(out, "\nExecStart=/usr/local/bin/nodes-agent run\n") {
		t.Errorf("%d %s", code, out)
	}
	if code, out := call("x\n", "join", "--url", "https://nodes.example.org"); code != 1 || !strings.Contains(out, "systemd") {
		t.Errorf("without systemd: %d %s", code, out)
	}
	for _, dir := range []string{"run/systemd/system", "dev/net"} {
		_ = os.MkdirAll(filepath.Join(root, dir), 0o755)
	}
	_ = os.WriteFile(filepath.Join(root, "dev/net/tun"), nil, 0o600)
	if code, out := call("\n", "join", "--url", "https://nodes.example.org"); code != 1 || !strings.Contains(out, "no join token") {
		t.Errorf("without a token: %d %s", code, out)
	}
	if code, out := call("secret-token\n", "join", "--url", "http://nodes.example.org"); code != 1 || strings.Contains(out, "secret-token") {
		t.Errorf("without TLS: %d %s", code, out)
	}
	for _, command := range []string{"install", "limit"} {
		if code, out := call("", command); code != 1 || !strings.Contains(out, "has not joined") {
			t.Errorf("%s before the join: %d %s", command, code, out)
		}
	}
	if code, out := call("", "uninstall"); code != 0 {
		t.Errorf("%d %s", code, out)
	}
	for _, lost := range []string{"dev/net/tun", "run/systemd"} {
		_ = os.RemoveAll(filepath.Join(root, lost))
		if code, out := call("", "uninstall"); code != 0 {
			t.Errorf("uninstall without /%s: %d %s", lost, code, out)
		}
	}
}

func TestTheStatus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RUNTIME_DIRECTORY", dir)
	show := func(st agent.Status) (int, string) {
		raw, _ := json.Marshal(st)
		_ = os.WriteFile(agent.StatusFile(dir), raw, 0o600)
		var out bytes.Buffer
		return run([]string{"status"}, nil, &out, &out, service.Service{Root: dir}), out.String()
	}
	st := agent.Status{
		Version: "dev", Node: "laptop", Address: "100.97.0.2", Service: "ok", WrittenAt: time.Now(), Names: map[string]string{"1": "platform", "2": "laptop", "3": "nas"},
		Paths: []control.Path{{Peer: "1", Way: "gateway", Gateway: "1"}, {Peer: "3", Way: "gateway", Gateway: "1", Problem: "no answer from 192.168.1.5:27812"}},
	}
	if code, out := show(st); code != 0 || !strings.Contains(out, "gateway platform") || !strings.Contains(out, "no answer from") {
		t.Errorf("%d\n%s", code, out)
	}
	st.Via, st.Passes = "platform", "no: this node reaches the control service only through another one"
	if _, out := show(st); !strings.Contains(out, "through the node platform") || !strings.Contains(out, "through this one: "+st.Passes) {
		t.Error(out)
	}
	busy := 12.5
	st.Resources = &control.Resources{
		Memory: control.Memory{TotalBytes: 16 << 30, AvailableBytes: 10 << 30, UsedBytes: 6 << 30}, CPU: control.CPU{Cores: 4, BusyPercent: &busy},
		FileSystems:             []control.FileSystem{{MountPoint: "/", SizeBytes: 250 << 30, UsedBytes: 100 << 30, AvailableBytes: 137 << 30}},
		UnmeasurableMountPoints: []string{"/home", "/srv"},
	}
	st.Hidden, st.MeasuredAt = []string{"/home"}, time.Now()
	out := ""
	if _, out = show(st); !strings.Contains(out, "memory: 6.0 GiB used of 16.0 GiB, 10.0 GiB available") || !strings.Contains(out, "processors: 4, 12.5 % busy") ||
		!strings.Contains(out, "/                        100.0 GiB used of 250.0 GiB, 137.0 GiB available") ||
		!strings.Contains(out, "/home                    hidden: another mount covers it") || !strings.Contains(out, "/srv                     cannot be measured") ||
		strings.Contains(out, "measured ") {
		t.Error(out)
	}
	if strings.Contains(out, "load") {
		t.Errorf("a load that nobody measured:\n%s", out)
	}
	seconds, cpus, wait := 30, 12, 41.7
	st.Resources.Load = &control.Load{Seconds: &seconds, Average: &control.AverageLoad{OneMinute: 23.7, CPUs: &cpus, Of: control.OfHost},
		Busy: &control.BusyLoad{Percent: 17, CPUs: 12, Of: control.OfMachine}, Waiting: &control.WaitingLoad{IOPercent: &wait, Of: control.OfContainer}}
	if _, out = show(st); !strings.Contains(out, "load: 23.70 on 12 processors (of the host)\n") || !strings.Contains(out, "in the last 30 s: processors 17.0 % busy\n") ||
		!strings.Contains(out, "waited for a processor - of the time, for a disk 41.7 %, all of it for a disk - (of the container)") {
		t.Error(out)
	}
	st.Resources.CPU.BusyPercent, st.MeasuredAt = nil, time.Now().Add(-time.Minute)
	if _, out = show(st); !strings.Contains(out, "how busy is known after the next sample") || !strings.Contains(out, "measured 1m0s ago") {
		t.Error(out)
	}
	why := "no way to platform"
	st.Shares = []control.ReportedShare{{Subnet: "172.16.32.0/24", State: "working", Services: 3}}
	st.Uses = []control.ReportedUse{{Subnet: "10.231.0.0/20", State: "waiting", Problem: &why}}
	if _, out = show(st); !strings.Contains(out, "shares 172.16.32.0/24: working, 3 services\n") || !strings.Contains(out, "uses the shared network 10.231.0.0/20: waiting (no way to platform)\n") {
		t.Error(out)
	}
	if strings.Contains(out, "devices") || strings.Contains(out, "proxy") {
		t.Error("a node without devices and proxy speaks of them: " + out)
	}
	st.Devices, st.Proxy = &agent.DevicesStatus{Registered: 3, Connected: 1}, &agent.ProxyStatus{Address: agent.ProxyAddress, Problem: "address already in use"}
	if _, out = show(st); !strings.Contains(out, "devices that come in here: 3, connected: 1\n") || !strings.Contains(out, "not at 127.0.0.1:47813 yet: address already in use\n") {
		t.Error(out)
	}
	st.Devices.Problem = "none is let in"
	if _, out = show(st); !strings.Contains(out, "devices that come in here: 3, BUT none is let in\n") {
		t.Error(out)
	}
	st.Proxy.Problem = ""
	if _, out = show(st); !strings.Contains(out, "programs of this machine: 127.0.0.1:47813\n") {
		t.Error(out)
	}
	st.Refused = true
	if code, _ := show(st); code != 1 {
		t.Error("a refused node is well")
	}
	st.Refused, st.WrittenAt = false, time.Now().Add(-time.Hour)
	if code, out := show(st); code != 1 || !strings.Contains(out, "DOES NOT RUN") {
		t.Errorf("%d %s", code, out)
	}
}

func TestTheVerdict(t *testing.T) {
	three := map[string]string{"1": "platform", "2": "laptop", "3": "nas"}
	up, none := control.Path{Peer: "1", Way: "gateway"}, control.Path{Peer: "3", Way: "none"}
	for _, c := range []struct {
		st    *agent.Status
		works bool
		says  string
	}{
		{nil, false, "DOES NOT RUN"},
		{&agent.Status{Service: "no answer: x", Names: three, Paths: []control.Path{up, up}}, false, "CONTROL SERVICE"},
		{&agent.Status{Service: "ok", Names: map[string]string{"2": "laptop"}}, true, "first one"},
		{&agent.Status{Service: "ok", Names: three, Paths: []control.Path{none, none}}, false, "NO OTHER NODE"},
		{&agent.Status{Service: "ok", Names: three, Paths: []control.Path{up, none}}, true, "1 of 2"},
		{&agent.Status{Service: "ok", Names: three, Paths: []control.Path{up, up}}, true, "all 2"},
	} {
		if works, says := judge(c.st); works != c.works || !strings.Contains(says, c.says) {
			t.Errorf("%+v: %t %s", c.st, works, says)
		}
	}
}

// Only the agent that was just started counts: an old status says nothing.
func TestSettled(t *testing.T) {
	root := t.TempDir()
	s := service.Service{Root: root}
	_ = os.MkdirAll(s.RuntimeDir(), 0o755)
	write := func(st agent.Status) {
		raw, _ := json.Marshal(st)
		_ = os.WriteFile(agent.StatusFile(s.RuntimeDir()), raw, 0o600)
	}
	since := time.Now()
	write(agent.Status{Service: "ok", WrittenAt: since.Add(-time.Second), Names: map[string]string{"1": "a"}})
	if st := settled(t.Context(), s, since, 0); st != nil {
		t.Error("the status of the agent before is taken")
	}
	write(agent.Status{Service: "ok", WrittenAt: since.Add(time.Second), Names: map[string]string{"1": "a"}})
	if st := settled(t.Context(), s, since, time.Minute); st == nil {
		t.Error("no status")
	}
}
