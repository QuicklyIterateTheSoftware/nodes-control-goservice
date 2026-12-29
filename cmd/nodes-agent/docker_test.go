package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// The deployed runner writes the output of `unit` to the first unit's file.
func TestTheUnits(t *testing.T) {
	call := func(args ...string) (int, string) {
		var out bytes.Buffer
		return run(args, nil, &out, &out, service.Service{Root: t.TempDir()}), out.String()
	}
	if code, out := call("unit"); code != 0 || out != string(service.UnitFile()) {
		t.Errorf("%d %s", code, out)
	}
	if code, out := call("unit", "docker"); code != 0 || out != string(service.DockerUnitFile()) {
		t.Errorf("%d %s", code, out)
	}
	for _, args := range [][]string{{"unit", "x"}, {"unit", "docker", "x"}, {"docker", "docker"}, {"version", "docker"}} {
		if code, out := call(args...); code != 2 || !strings.Contains(out, "nodes-agent unit docker") {
			t.Errorf("%q: %d %s", args, code, out)
		}
	}
}

// Without a loop of its own the process would say for ever that there is no Docker.
func TestTheSecondProcessHasItsLoop(t *testing.T) {
	s := service.Service{Root: t.TempDir()}
	t.Setenv("CONFIGURATION_DIRECTORY", "")
	o := dockerOptions(slog.New(slog.DiscardHandler), s)
	if o.Loop == nil {
		t.Error("it has none")
	}
	if o.ControlFile != s.ControlFile() {
		t.Errorf("ControlFile = %q, want %q", o.ControlFile, s.ControlFile())
	}
	cfg := filepath.Join(t.TempDir(), "nodes-agent")
	t.Setenv("CONFIGURATION_DIRECTORY", cfg)
	o = dockerOptions(slog.New(slog.DiscardHandler), s)
	if o.ControlFile != agent.ControlFile(cfg) {
		t.Errorf("ControlFile with CONFIGURATION_DIRECTORY = %q, want %q", o.ControlFile, agent.ControlFile(cfg))
	}
}

func TestTheStatusOfTheContainers(t *testing.T) {
	root := t.TempDir()
	s := service.Service{Root: root}
	t.Setenv("RUNTIME_DIRECTORY", filepath.Join(root, "vpn"))
	_ = os.MkdirAll(filepath.Join(root, "vpn"), 0o755)
	raw, _ := json.Marshal(agent.Status{Version: "dev", Service: "ok", WrittenAt: time.Now()})
	_ = os.WriteFile(agent.StatusFile(filepath.Join(root, "vpn")), raw, 0o600)
	show := func() string {
		t.Helper()
		var out bytes.Buffer
		if code := run([]string{"status"}, nil, &out, &out, s); code != 0 {
			t.Errorf("it ends with %d", code)
		}
		_, block, _ := strings.Cut(out.String(), "containers: ")
		return block
	}
	if out := show(); !strings.Contains(out, "not installed") || strings.Count(out, "\n") != 1 {
		t.Error(out)
	}
	_ = os.MkdirAll(filepath.Join(root, "etc/systemd/system"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "etc/systemd/system", service.DockerUnit), nil, 0o600)
	if out := show(); !strings.Contains(out, "does not run") || strings.Count(out, "\n") != 1 {
		t.Error(out)
	}
	_ = os.MkdirAll(s.DockerRuntimeDir(), 0o755)
	write := func(st containers.Status) {
		raw, _ := json.Marshal(st)
		_ = os.WriteFile(containers.StatusFile(s.DockerRuntimeDir()), raw, 0o600)
	}
	now := time.Now()
	write(containers.Status{Version: "dev", WrittenAt: now, Docker: "29.1", Swarm: "worker", Wanted: 3, Running: 2, Service: "ok", LastContact: now})
	if out := show(); !strings.Contains(out, "29.1, swarm: worker") || !strings.Contains(out, "2 of 3") || !strings.Contains(out, now.Format(time.RFC3339)) {
		t.Error(out)
	}
	if out := show(); strings.Contains(out, "services") || strings.Contains(out, "range") {
		t.Errorf("a worker has nothing to do with services: %s", out)
	}
	four := 4
	write(containers.Status{Version: "dev", WrittenAt: now, Docker: "29.1", Swarm: "manager", SwarmRange: "172.16.0.0/20, a /24 for each network", Services: 5, ServicesRunning: &four})
	if out := show(); !strings.Contains(out, "4 of 5") || !strings.Contains(out, "172.16.0.0/20, a /24 for each network\n") || strings.Count(out, "services") != 1 {
		t.Error(out)
	}
	write(containers.Status{Version: "dev", WrittenAt: now, Docker: "29.1", Swarm: "manager", Services: 5})
	if out := show(); !strings.Contains(out, "the swarm does not answer; 5 are wanted") {
		t.Error(out)
	}
	if out := show(); strings.Contains(out, "cleanup") {
		t.Errorf("an agent of before knows no cleanup: %s", out)
	}
	write(containers.Status{Version: "dev", WrittenAt: now, Docker: "29.1", Cleanup: &containers.CleanupStatus{}})
	if out := show(); !strings.Contains(out, "has not looked yet; removed 0 things") {
		t.Error(out)
	}
	write(containers.Status{Version: "dev", WrittenAt: now, Docker: "29.1", Cleanup: &containers.CleanupStatus{LookedAt: now, Removed: 3, FreedBytes: 3 << 29}})
	if out := show(); !strings.Contains(out, "last looked "+now.Format(time.RFC3339)+"; removed 3 things in the last 30 days, which freed 1.5 GiB\n") {
		t.Error(out)
	}
	write(containers.Status{Version: "dev", WrittenAt: now.Add(-time.Hour), Service: "no answer: x"})
	if out := show(); !strings.Contains(out, "DOES NOT RUN") || !strings.Contains(out, "does not answer") || !strings.Contains(out, "no answer: x") {
		t.Error(out)
	}
	_ = os.Remove(agent.StatusFile(filepath.Join(root, "vpn")))
	var out bytes.Buffer
	if code := run([]string{"status"}, nil, &out, &out, s); code != 1 || !strings.Contains(out.String(), "containers: ") {
		t.Errorf("without the tunnels: %d %s", code, out.String())
	}
}

// A join installs both services. What goes wrong with the second one is said, and the node works.
func TestAJoinWithoutTheSecondService(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	client = &http.Client{Transport: toService{e.URL}}
	t.Cleanup(func() { client = nil })
	for _, fails := range []bool{false, true} {
		p := newPlace(t)
		var units []string
		well := p.Systemctl
		p.Systemctl = func(args ...string) error {
			if args[0] == "restart" {
				units = append(units, args[len(args)-1])
			}
			if fails && slices.Contains(args, service.DockerUnit) {
				return errors.New("no such thing")
			}
			return well(args...)
		}
		var out bytes.Buffer
		code := run([]string{"join", "--url", "https://nodes." + testkit.Domain}, strings.NewReader(e.Token(t, "laptop")+"\n"), &out, &out, p.Service)
		if code != 0 || !p.runs || !strings.Contains(out.String(), "THIS NODE WORKS") || strings.Contains(out.String(), "service for containers could not") != fails {
			t.Errorf("%d, runs: %t\n%s", code, p.runs, out.String())
		}
		if !fails && !slices.Equal(units, []string{service.Unit, service.DockerUnit, service.UpdateUnit}) {
			t.Errorf("%q", units)
		}
	}
}
