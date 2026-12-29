package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/surroundings"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// quiet is a machine on which nothing happens.
var quiet = surroundings.Machine{Run: func(string, ...string) (string, error) { return "", nil }, Exists: func(string) bool { return true }, Host: func() string { return "laptop" }}

// lines answers a command with the text under the first key that it begins with.
func lines(host string, answers map[string]string) surroundings.Machine {
	return surroundings.Machine{Host: func() string { return host }, Exists: func(string) bool { return true }, Run: func(name string, args ...string) (string, error) {
		line := strings.Join(append([]string{name}, args...), " ")
		for start, text := range answers {
			if strings.HasPrefix(line, start) {
				return text, nil
			}
		}
		return "", nil
	}}
}

func on(t *testing.T, m surroundings.Machine) { look = m; t.Cleanup(func() { look = quiet }) }

func TestTheLineIsAll(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "qits-ci", "nas")
	client = &http.Client{Transport: toService{e.URL}}
	t.Cleanup(func() { client = nil })
	paste := func(p *place, target string) (int, string) {
		t.Helper()
		token := e.Token(t, target)
		t.Setenv(tokenVariable, token)
		run1 := p.Systemctl
		p.Systemctl = func(args ...string) error {
			if os.Getenv(tokenVariable) != "" {
				t.Error("systemctl gets the token")
			}
			return run1(args...)
		}
		var out bytes.Buffer
		code := run([]string{"join", "--url", "https://nodes." + testkit.Domain}, strings.NewReader(""), &out, &out, p.Service)
		if strings.Contains(out.String(), token) {
			t.Errorf("the token is shown: %s", out.String())
		}
		return code, out.String()
	}
	has := func(out string, wanted ...string) {
		t.Helper()
		for _, w := range wanted {
			if hasNot, ok := strings.CutPrefix(w, "!"); ok == strings.Contains(out, strings.TrimPrefix(w, "!")) {
				t.Errorf("want %q (not: %t) in\n%s", hasNot, ok, out)
			}
		}
	}

	p := newPlace(t)
	code, out := paste(p, "laptop")
	if code != 0 {
		t.Fatal(out)
	}
	has(out, "This machine (laptop) is now the node laptop, 100.97.0.1.", "THIS NODE WORKS", "Nothing else on this machine changed.", "!RIGHT MACHINE", "!Enter", "!Join token", "!INTERRUPTED")
	before, _ := looks(p.Service)
	if _, err := os.Stat(before); err != nil {
		t.Error(err)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "changed.") {
		t.Errorf("this is not the end:\n%s", out)
	}

	// Another name in qits-system says nothing.
	on(t, lines("DESKTOP-EXAMPLE", nil))
	_, out = paste(newPlace(t), "nas")
	has(out, "This machine (DESKTOP-EXAMPLE) is now the node nas", "!RIGHT MACHINE")
	// The name of another node does, and so does a node that gets another name.
	look = lines("laptop.home.example", nil)
	_, out = paste(newPlace(t), "qits-ci")
	has(out, "IS THIS THE RIGHT MACHINE? It is the node qits-ci now, but there is another node that is called laptop", "nodes-agent uninstall")
	look = quiet
	_, out = paste(p, "nas")
	has(out, "it was the node laptop until now")

	// Something changes meanwhile.
	n := 0
	changing := lines("laptop", nil)
	changing.Run = func(name string, args ...string) (string, error) {
		switch {
		case name == "ip" && args[0] == "route":
			if n++; n > 1 {
				return "default via 192.168.1.1 dev eth0\n100.97.0.0/24 dev nodes0\n10.0.0.0/8 dev tun7\n", nil
			}
			return "default via 192.168.1.1 dev eth0\n192.168.9.0/24 dev eth1\n", nil
		case name == "ufw":
			return "Status: active\n", nil
		case name == "nmcli":
			return "eth0:connected\nnodes0:connected\n", nil
		}
		return "", nil
	}
	look = changing
	p = newPlace(t)
	stop := p.Systemctl
	p.Systemctl = func(args ...string) error { // the agent writes its port into the state
		if s, err := agent.Load(p.StateDir()); err == nil && s.Port == 0 {
			s.Port = 27812
			_ = s.Save(p.StateDir())
		}
		return stop(args...)
	}
	_, out = paste(p, "laptop")
	has(out, "SOMETHING ELSE ON THIS MACHINE CHANGED", "routes: - 192.168.9.0/24 dev eth1", "routes: + 10.0.0.0/8 dev tun7", "!100.97.0.0", "sudo nodes-agent uninstall",
		"!Nothing else", "sudo ufw allow 27812/udp", "NETWORKMANAGER CAN TAKE")

	// A join that fails after the service has taken it.
	look = quiet
	p = newPlace(t)
	p.fail = func(c string) bool { return c == "restart" }
	code, out = paste(p, "laptop")
	has(out, "taken off again", "Nothing else on this machine changed.")
	if code != 1 || p.Installed() {
		t.Error(code)
	}
}

func TestWithoutTheControlServiceNothingHappens(t *testing.T) {
	status := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/nodes/q/health/ready" {
			t.Error("it asks for " + r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	client = &http.Client{Transport: toService{srv.URL}}
	t.Cleanup(func() { client = nil })
	on(t, lines("x", map[string]string{"systemctl show qits-node-tunnel": "LoadState=loaded\nActiveState=inactive\n"}))
	try := func() string {
		p := newPlace(t)
		t.Setenv(tokenVariable, "qits_node_x")
		var out bytes.Buffer
		if code := run([]string{"join", "--url", "https://nodes.example.org"}, nil, &out, &out, p.Service); code != 1 || len(p.calls) > 0 {
			t.Errorf("%d %q", code, p.calls)
		}
		if _, err := os.Stat(p.StateDir()); err == nil {
			t.Error("something was written")
		}
		return out.String()
	}
	status = 503
	if out := try(); !strings.Contains(out, "not ready. Nothing was changed") {
		t.Error(out)
	}
	srv.Close()
	if out := try(); !strings.Contains(out, "does not answer") || !strings.Contains(out, "Nothing was changed") || !strings.Contains(out, "systemctl start qits-node-tunnel") {
		t.Error(out)
	}
}

func TestTheStatusOfTheMachine(t *testing.T) {
	p := newPlace(t)
	_ = os.WriteFile(p.Root+"/etc/systemd/system/nodes-agent.service", nil, 0o600)
	_ = p.Systemctl("restart")
	raw := `{"version":"dev","node":"laptop","address":"100.97.0.1","service":"ok","names":{"1":"laptop"},"passes":"yes","writtenAt":"` + time.Now().Format(time.RFC3339) + `"}`
	_ = os.WriteFile(agent.StatusFile(p.RuntimeDir()), []byte(raw), 0o600)
	well := map[string]string{
		"ip -br addr show nodes0": "nodes0  UNKNOWN  100.97.0.1/24\n", "systemctl show nodes-agent.service": "UnitFileState=enabled\nMemoryPeak=31000000\nMemoryMax=134217728\n",
		"systemctl show qits-node-tunnel": "LoadState=loaded\nActiveState=active\n", "nmcli": "nodes0:connected (externally)\n",
	}
	show := func(change ...string) (int, string) {
		answers := map[string]string{}
		for k, v := range well {
			answers[k] = v
		}
		if len(change) > 0 {
			answers[change[0]] = change[1]
		}
		on(t, lines("laptop", answers))
		var out bytes.Buffer
		return run([]string{"status"}, nil, &out, &out, p.Service), out.String()
	}
	code, out := show()
	for _, w := range []string{"has 100.97.0.1", "starts by itself", "at most 30 MiB so far, of 128 MiB", "old tunnel", "through this one: yes"} {
		if code != 0 || !strings.Contains(out, w) {
			t.Errorf("%d, no %q in\n%s", code, w, out)
		}
	}
	for _, c := range [][]string{
		{"ip -br addr show nodes0", "nodes0 UNKNOWN\n", "HAS NOT ITS ADDRESS"},
		{"systemctl show nodes-agent.service", "UnitFileState=disabled\n", "systemctl enable"},
		{"systemctl show qits-node-tunnel", "LoadState=loaded\nActiveState=failed\n", "DOES NOT RUN (failed)"},
		{"nmcli", "nodes0:connected\n", "NETWORKMANAGER"},
	} {
		if code, out := show(c[0], c[1]); code != 1 || !strings.Contains(out, c[2]) {
			t.Errorf("%d, no %q in\n%s", code, c[2], out)
		}
	}
	if code, out := show("ufw status", "Status: active\n\n22/tcp ALLOW Anywhere\n"); code != 0 || !strings.Contains(out, "through this one: no: ufw") || !strings.Contains(out, "sudo ufw allow in on nodes0 to any port 27813 proto tcp") {
		t.Errorf("%d, ufw closes the port for calls passed on\n%s", code, out)
	}
	if _, out := show(); strings.Contains(out, "ufw") {
		t.Error("a hint about ufw where it does not run: " + out)
	}
	if _, out := show("systemctl show qits-node-tunnel", "LoadState=not-found\nActiveState=inactive\n"); strings.Contains(out, "old tunnel") {
		t.Error("a tunnel that this machine never had: " + out)
	}
}

// What the watch says at the end.
func TestTheWatchOfTheOldTunnel(t *testing.T) {
	p := newPlace(t)
	at := time.Now()
	for _, c := range []struct {
		missed []time.Time
		says   string
	}{{nil, "The old tunnel worked all the time."}, {[]time.Time{at}, ""}, {[]time.Time{at, at}, "THE OLD TUNNEL WAS INTERRUPTED: 2 questions"}} {
		var out bytes.Buffer
		(&comparison{old: true, end: func() []time.Time { return c.missed }}).tell(&out, p.Service)
		if !strings.Contains(out.String(), c.says) {
			t.Errorf("%d: %s", len(c.missed), out.String())
		}
	}
}

// `nodes-agent status` prefers read-only control.json when probing the old tunnel, falls back to state.json only on
// ErrNotExist without creating control.json, and fails closed when control.json is damaged.
func TestStatusOldTunnelPrefersControlFile(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	client = &http.Client{Transport: recordHost{base: toService{srv.URL}, seen: &seen}}
	t.Cleanup(func() { client = nil })

	p := newPlace(t)
	_ = os.WriteFile(p.Root+"/etc/systemd/system/nodes-agent.service", nil, 0o600)
	_ = p.Systemctl("restart")
	raw := `{"version":"dev","node":"laptop","address":"100.97.0.1","service":"ok","names":{"1":"laptop"},"writtenAt":"` + time.Now().Format(time.RFC3339) + `"}`
	_ = os.WriteFile(agent.StatusFile(p.RuntimeDir()), []byte(raw), 0o600)
	on(t, lines("laptop", map[string]string{
		"ip -br addr show nodes0":            "nodes0  UNKNOWN  100.97.0.1/24\n",
		"systemctl show nodes-agent.service": "UnitFileState=enabled\n",
		"systemctl show qits-node-tunnel":    "LoadState=loaded\nActiveState=active\n",
		"nmcli":                              "nodes0:connected (externally)\n",
	}))

	stateRaw, err := os.ReadFile("../../internal/agent/testdata/oldest-state.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.StateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agent.File(p.StateDir()), stateRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Pre-migration node (no control.json): falls back to state.json without creating control.json.
	var out bytes.Buffer
	if code := run([]string{"status"}, nil, &out, &out, p.Service); code != 0 {
		t.Fatalf("status without control.json: %d\n%s", code, out.String())
	}
	if len(seen) != 1 || seen[0] != "nodes.example.org" {
		t.Errorf("probed %q, want [nodes.example.org]", seen)
	}
	if _, err := os.Stat(p.ControlFile()); !os.IsNotExist(err) {
		t.Errorf("status created control.json: %v", err)
	}

	// 2. control.json exists and state.json is tampered: probes control.json URL only.
	if err := agent.SaveControl(p.ControlFile(), "https://nodes.trusted.example", ""); err != nil {
		t.Fatal(err)
	}
	st, err := agent.Load(p.StateDir())
	if err != nil {
		t.Fatal(err)
	}
	st.URL = "https://nodes.attacker.example"
	if err := st.Save(p.StateDir()); err != nil {
		t.Fatal(err)
	}
	seen = nil
	out.Reset()
	if code := run([]string{"status"}, nil, &out, &out, p.Service); code != 0 {
		t.Fatalf("status with control.json: %d\n%s", code, out.String())
	}
	if len(seen) != 1 || seen[0] != "nodes.trusted.example" {
		t.Errorf("probed %q, want [nodes.trusted.example]", seen)
	}

	// 3. Damaged control.json fails closed and never probes state.json.
	if err := os.WriteFile(p.ControlFile(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	seen = nil
	out.Reset()
	if code := run([]string{"status"}, nil, &out, &out, p.Service); code != 1 || !strings.Contains(out.String(), "DOES NOT ANSWER") {
		t.Fatalf("status with damaged control.json: %d\n%s", code, out.String())
	}
	if len(seen) != 0 {
		t.Errorf("probed %q after damaged control.json", seen)
	}
}

type recordHost struct {
	base http.RoundTripper
	seen *[]string
}

func (r recordHost) RoundTrip(req *http.Request) (*http.Response, error) {
	*r.seen = append(*r.seen, req.URL.Host)
	return r.base.RoundTrip(req)
}
