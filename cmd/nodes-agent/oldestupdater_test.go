package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/update"
)

// The keeper of a computer that was off for long is as old as the first release of nodes-17, and exchanges its program for this one: every new program has to
// pass its checks, or that computer gets no update any more. What is here is that keeper's code (internal/agent/update), as it was. Do not change it. It goes
// when no node has that release any more (`qits nodes list`). The question to the control service is in internal/server/oldestupdater_test.go.

// oldUnits are the units that it asks a new program for, and the line that has to be in each.
var oldUnits = []struct{ start, args string }{
	{"/usr/local/bin/nodes-agent run", "unit"},
	{"/usr/local/bin/nodes-agent docker", "unit docker"},
	{"/var/lib/nodes-agent-update/nodes-agent update", "unit update"},
}

func oldStarts(unit []byte, command string) bool {
	return len(unit) < 64<<10 && strings.Contains("\n"+string(unit)+"\n", "\nExecStart="+command+"\n")
}

// oldStatus is what it reads of the two status files.
type oldStatus struct {
	Version     string    `json:"version"`
	Service     string    `json:"service"`
	LastContact time.Time `json:"lastContact"`
	WrittenAt   time.Time `json:"writtenAt"`
	Paths       []struct {
		Way string `json:"way"`
	} `json:"paths"`
}

func (s oldStatus) reaches() bool {
	for _, p := range s.Paths {
		if p.Way != "" && p.Way != "none" {
			return true
		}
	}
	return false
}

func oldRead(dir string) (st oldStatus) {
	raw, err := os.ReadFile(filepath.Join(dir, "status.json"))
	if err != nil || len(raw) > 4<<20 || json.Unmarshal(raw, &st) != nil {
		return oldStatus{}
	}
	return st
}

func TestTheOldestKeeperTakesThisProgram(t *testing.T) {
	p := joined(t)
	call := func(line string) (string, int) {
		var out bytes.Buffer
		code := run(strings.Fields(line), nil, &out, io.Discard, p.Service)
		return out.String(), code
	}
	if out, code := call("version"); code != 0 || strings.TrimSpace(out) != version {
		t.Errorf("version: %d %q", code, out)
	}
	for _, u := range oldUnits {
		if out, code := call(u.args); code != 0 || !oldStarts([]byte(out), u.start) {
			t.Errorf("%s: %d %s", u.args, code, out)
		}
	}
	if _, code := call("something else"); code != 2 {
		t.Errorf("%d for a command that is not known", code)
	}

	// The new program asks the real service, as the node that the old one joined as.
	if _, code := call("update --check"); code != 0 {
		t.Errorf("update --check: %d", code)
	}
	client = &http.Client{Transport: &door{}}
	if _, code := call("update --check"); code == 0 {
		t.Error("update --check says that all is well with a service that refuses it")
	}

	// It runs the new program from this file, with this unit, before it keeps it: under systemd, which here is only a command that says that all is well.
	raw, err := os.ReadFile(p.Binary())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.UpdateDir(), "new"), raw, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\necho ActiveState=active\necho MainPID=7\necho NRestarts=0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", bin+":"+path)
	if out, code := call("update --try"); code != 0 {
		t.Errorf("update --try: %d %s", code, out)
	}
	t.Setenv("PATH", t.TempDir())
	if _, code := call("update --try"); code == 0 {
		t.Error("update --try says that all is well where systemd says nothing")
	}
	t.Setenv("PATH", path)

	// The mark of the build, as docker/Dockerfile puts it into the program.
	dockerfile, err := os.ReadFile("../../docker/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	linked := strings.ReplaceAll(string(dockerfile), "$build", strings.Repeat("0", 64))
	if !regexp.MustCompile(`-X main\.build=nodes-agent-build:([0-9a-f]{64})`).MatchString(linked) {
		t.Error("the program has no mark that the oldest keeper finds")
	}

	// The places that it knows.
	at := service.Service{}
	for got, want := range map[string]string{
		at.Binary(): "/usr/local/bin/nodes-agent", at.Keeper(): "/var/lib/nodes-agent-update/nodes-agent", at.Journal(): "/var/lib/nodes-agent-update/state.json",
		at.StateDir(): "/var/lib/private/nodes-agent", at.RuntimeDir(): "/run/nodes-agent", at.DockerRuntimeDir(): "/run/nodes-agent-docker",
		at.UnitPath(service.Unit): "/etc/systemd/system/nodes-agent.service", at.UnitPath(service.DockerUnit): "/etc/systemd/system/nodes-agent-docker.service",
		at.UnitPath(service.UpdateUnit): "/etc/systemd/system/nodes-agent-update.service", at.Staged(): "/var/lib/nodes-agent-update/new",
		at.LockFile(): "/var/lib/nodes-agent-update/lock", at.LifeFile(): "/var/lib/nodes-agent-update/life.json",
	} {
		if got != want {
			t.Errorf("%s, not %s", got, want)
		}
	}
}

func TestTheOldestKeeperReadsTheStatusOfThisProgram(t *testing.T) {
	now := time.Date(2027, 6, 1, 12, 0, 0, 0, time.UTC)
	for name, one := range map[string]struct {
		file   string
		status any
		paths  bool
	}{
		"network": {agent.StatusFile("x"), agent.Status{Version: "2027.601.1", Service: "ok", LastContact: now, WrittenAt: now.Add(time.Second),
			Paths: []control.Path{{Way: control.WayNone}, {Way: control.WayGateway}}}, true},
		"containers": {containers.StatusFile("x"), containers.Status{Version: "2027.601.1", Service: "ok", LastContact: now, WrittenAt: now.Add(time.Second)}, false},
	} {
		raw, err := json.Marshal(one.status)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(one.file)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		st := oldRead(dir)
		if st.Version != "2027.601.1" || st.Service != "ok" || !st.LastContact.Equal(now) || !st.WrittenAt.Equal(now.Add(time.Second)) || st.reaches() != one.paths {
			t.Errorf("%s: read as %+v", name, st)
		}
	}
	raw, _ := json.Marshal(agent.Status{Paths: []control.Path{{Way: control.WayNone}}})
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "status.json"), raw, 0o600)
	if oldRead(dir).reaches() {
		t.Error("a node that is not reached counts as reached")
	}
}

// The oldest keeper is cut off right after it has made this program the keeper: then this one finds its journal, and has to see that all was done.
func TestTheJournalOfTheOldestKeeper(t *testing.T) {
	p := joined(t)
	program, err := os.ReadFile(p.Keeper())
	if err != nil {
		t.Fatal(err)
	}
	const zeros = "0000000000000000000000000000000000000000000000000000000000000000"
	old := `{"version":1,"step":"proof","offer":{"version":"2027.601.1","build":"` + zeros + `","sha256":"` + sha(program) + `","offeredAt":"2027-06-01T12:00:00Z"},` +
		`"units":{"nodes-agent.service":"` + zeros + `","nodes-agent-docker.service":"` + zeros + `"},"before":{"network":true,"nodes":true,"runs":true,"docker":true},"cuts":1}`
	if err := os.WriteFile(p.Journal(), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	o := updateOptions(io.Discard, p.Service)
	o.Log = slog.New(slog.NewTextHandler(&log, nil))
	o.Sleep = func(ctx context.Context, _ time.Duration) bool { return false }
	o.Systemctl = func(_ context.Context, args ...string) (string, error) {
		t.Errorf("systemctl %q", args)
		return "", nil
	}
	if err := update.Run(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p.Journal())
	var j struct{ Step string }
	if err := json.Unmarshal(raw, &j); err != nil || j.Step != "" || strings.Contains(log.String(), "damaged") {
		t.Errorf("%v %s\n%s", err, raw, log.String())
	}
}

func sha(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// This program sees by the note of the oldest updater that it works, and leaves it alone.
func TestTheLifeOfTheOldestKeeper(t *testing.T) {
	p := joined(t)
	keeper, unit := []byte("the oldest one"), []byte("its unit")
	_ = os.WriteFile(p.Keeper(), keeper, 0o755)
	_ = os.WriteFile(p.UnitPath(service.UpdateUnit), unit, 0o644)
	if err := os.WriteFile(p.LifeFile(), []byte(`{"keeper":"`+sha(keeper)+`","unit":"`+sha(unit)+`","starts":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p.calls = nil
	if code := run([]string{"update", "--install"}, nil, io.Discard, io.Discard, p.Service); code != 0 || p.calls != nil {
		t.Errorf("%d, %q", code, p.calls)
	}
	if raw, _ := os.ReadFile(p.Keeper()); !bytes.Equal(raw, keeper) {
		t.Error("the keeper is another one")
	}
}
