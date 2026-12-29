package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const atStart = "NODES_AGENT_TEST_START"

// joined is a machine that is a node, with all three services.
func joined(t *testing.T) *place {
	t.Helper()
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	client = &http.Client{Transport: toService{e.URL}}
	t.Cleanup(func() { client = nil })
	p := newPlace(t)
	var out bytes.Buffer
	if code := run([]string{"join", "--url", "https://nodes." + testkit.Domain}, strings.NewReader(e.Token(t, "laptop")+"\n"), &out, &out, p.Service); code != 0 {
		t.Fatal(out.String())
	}
	if !strings.Contains(out.String(), "The agent updates itself") || !p.UpdaterEnabled() || p.calls[len(p.calls)-1] != "restart" {
		t.Errorf("%q\n%s", p.calls, out.String())
	}
	return p
}

func TestTheCommandsOfTheUpdates(t *testing.T) {
	p := joined(t)
	call := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := run(args, nil, &out, &out, p.Service)
		return code, out.String()
	}
	for _, args := range [][]string{{"update", "now"}, {"update", "--install", "--check"}, {"update", "--try", "--check"}, {"update", "--x"}, {"unit", "x"}} {
		if code, out := call(args...); code != 2 || !strings.Contains(out, "nodes-agent join --url") {
			t.Errorf("%q: %d", args, code)
		}
	}
	if code, out := call("unit", "update"); code != 0 || out != string(service.UpdateUnitFile()) {
		t.Errorf("%d %s", code, out)
	}
	if raw, _ := os.ReadFile(p.Keeper()); len(raw) == 0 {
		t.Error("no keeper")
	}

	// Somebody else is at the program: a person is told so, and nothing changes. The start of the network does not wait.
	unlock, err := p.Lock(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	busy = 10 * time.Millisecond
	t.Cleanup(func() { busy = time.Minute })
	p.calls = nil
	if code, out := call("install"); code != 1 || !strings.Contains(out, "Nothing was changed") || p.calls != nil {
		t.Errorf("%d %s, %q", code, out, p.calls)
	}
	if code, out := call("update", "--install"); code != 0 || out != "" || p.calls != nil {
		t.Errorf("%d %s", code, out)
	}
	unlock()

	// An installation by a person leaves the keeper to the third service, and one that is switched off stays off.
	_ = os.Remove(filepath.Join(p.Root, "etc/systemd/system/multi-user.target.wants", service.UpdateUnit))
	p.calls = nil
	if code, out := call("install"); code != 0 || strings.Contains(out, "updates itself") || slices.Contains(p.calls, "start") {
		t.Errorf("%d %s", code, out)
	}
	if code, out := call("uninstall"); code != 0 || p.UpdaterInstalled() || p.Installed() {
		t.Errorf("%d %s", code, out)
	}
	if _, err := os.Stat(p.UpdateDir()); err == nil {
		t.Error("the keeper is left")
	}
}

// A node that has joined before there was a file of root for the address of the control service: the updater may not write it, so the start line does, before
// the trial of the updater needs it.
func TestTheStartLineWritesTheAddressForTheUpdater(t *testing.T) {
	if strings.Contains(string(service.UpdateUnitFile()), "/etc/nodes-agent") {
		t.Fatal("the updater may write it itself")
	}
	p := joined(t)
	for _, path := range []string{p.ControlFile(), p.UnitPath(service.UpdateUnit), p.Keeper()} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	tried := false
	s := p.Service
	s.Systemctl = func(args ...string) error {
		if args[0] == "start" && args[1] == service.TrialUnit {
			_, err := agent.LoadControl(p.ControlFile())
			tried = err == nil
		}
		return nil
	}
	if err := installUpdater(t.Context(), s, time.Minute); err != nil || !tried || !p.UpdaterInstalled() {
		t.Errorf("%v, the file is there at the trial: %v", err, tried)
	}
}

// The network starts only when this has ended, so it ends, whatever hangs. That a failure and a missing program do not matter is the "-" in the unit.
func TestTheStartOfTheNetworkIsNeverHeldUp(t *testing.T) {
	p := newPlace(t)
	p.Systemctl = func(...string) error { select {} }
	begin := time.Now()
	if err := installUpdater(t.Context(), p.Service, 100*time.Millisecond); err == nil || time.Since(begin) > 5*time.Second {
		t.Errorf("%v after %s", err, time.Since(begin))
	}
	p = newPlace(t)
	p.Systemctl = func(...string) error { return errors.New("no") }
	if err := installUpdater(t.Context(), p.Service, time.Minute); err == nil {
		t.Error("no error")
	}

	// Somebody has the lock, as during an exchange, which is what starts the network then.
	p = newPlace(t)
	unlock, err := p.Lock(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	begin = time.Now()
	if err := installUpdater(t.Context(), p.Service, 10*time.Second); err != nil || time.Since(begin) > 2*time.Second || p.UpdaterInstalled() {
		t.Errorf("with the lock of somebody else: %v after %s", err, time.Since(begin))
	}
	unlock()

	// The whole program, with a systemctl that hangs with a child of its own, and one that is not there.
	for name, script := range map[string]string{"hangs": "#!/bin/sh\nsleep 60\n", "missing": ""} {
		p, bin := newPlace(t), t.TempDir()
		if script != "" {
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), atStart+"="+p.Root, "PATH="+bin+":/usr/bin:/bin")
		begin := time.Now()
		out, err := cmd.CombinedOutput()
		if took := time.Since(begin); took > starting+5*time.Second || err == nil {
			t.Errorf("%s: %v after %s, %s", name, err, took, out)
		}
		if p.UpdaterInstalled() { // nobody has seen that it can run
			t.Errorf("%s: it is installed", name)
		}
	}
}

// door is a control service with the door of the updates, in front of nothing.
type door struct {
	answer string
	asked  []string
}

func (d *door) RoundTrip(r *http.Request) (*http.Response, error) {
	raw, _ := io.ReadAll(r.Body)
	d.asked = append(d.asked, r.Method+" "+r.URL.String()+" "+string(raw))
	status := http.StatusOK
	if d.answer == "" || r.Header.Get("Nodes-Agent-Token") == "" {
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(d.answer)), Request: r}, nil
}

// A new program has to do this before it is kept: with the state of the agent, and the real question.
func TestTheQuestionOfANewProgram(t *testing.T) {
	p := joined(t)
	d := &door{}
	client = &http.Client{Transport: d}
	check := func() int {
		var out bytes.Buffer
		return run([]string{"update", "--check"}, nil, &out, &out, p.Service)
	}
	for answer, want := range map[string]int{"": 1, "<html>": 1, `{"state":"wait","reason":"x"}`: 0, `{"state":"current"}`: 0} {
		if d.answer = answer; check() != want {
			t.Errorf("%q: not %d", answer, want)
		}
	}
	raw, _ := os.ReadFile(p.Binary())
	want := fmt.Sprintf(`POST https://nodes.%s/nodes/api/agent/update {"platform":"%s-%s","installed":"%x","proven":false,"failed":null}`, testkit.Domain, runtime.GOOS, runtime.GOARCH, sha256.Sum256(raw))
	if d.asked[0] != want {
		t.Errorf("%s, not %s", d.asked[0], want)
	}
	// Its state cannot be read.
	_ = os.WriteFile(filepath.Join(p.StateDir(), "state.json"), []byte("{"), 0o600)
	if check() != 1 {
		t.Error("without a state")
	}
}
