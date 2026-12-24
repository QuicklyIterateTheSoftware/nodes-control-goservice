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
	for _, args := range [][]string{{}, {"dance"}, {"run", "now"}, {"join", "qits_node_x"}, {"status", "--url", "x"}} {
		if code, out := call("", args...); code != 2 || !strings.Contains(out, "nodes-agent join --url") {
			t.Errorf("%q: %d %s", args, code, out)
		}
	}
	if code, out := call("", "version"); code != 0 || out != "dev\n" {
		t.Errorf("%d %s", code, out)
	}
	if code, out := call("x\n", "join", "--url", "https://nodes-control.example.org"); code != 1 || !strings.Contains(out, "systemd") {
		t.Errorf("without systemd: %d %s", code, out)
	}
	_ = os.MkdirAll(filepath.Join(root, "run/systemd/system"), 0o755)
	if code, out := call("\n", "join", "--url", "https://nodes-control.example.org"); code != 1 || !strings.Contains(out, "no join token") {
		t.Errorf("without a token: %d %s", code, out)
	}
	if code, out := call("secret-token\n", "join", "--url", "http://nodes-control.example.org"); code != 1 || strings.Contains(out, "secret-token") {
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
	st.Refused = true
	if code, _ := show(st); code != 1 {
		t.Error("a refused node is well")
	}
	st.Refused, st.WrittenAt = false, time.Now().Add(-time.Hour)
	if code, out := show(st); code != 1 || !strings.Contains(out, "DOES NOT RUN") {
		t.Errorf("%d %s", code, out)
	}
}
