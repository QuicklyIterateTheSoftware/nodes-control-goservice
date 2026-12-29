package update

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// The mark is found wherever it is, also between two pieces that are read.
func TestTheBuildOfAProgram(t *testing.T) {
	path := filepath.Join(t.TempDir(), "program")
	for _, at := range []int{0, 1000, 64<<10 - 200, 64<<10 - 80, 64<<10 - 50, 64<<10 - 1, 64 << 10, 128<<10 - 100, 200 << 10} {
		text := strings.Repeat("x", at) + "nodes-agent-build:" + buildOf(7) + strings.Repeat("y", 1000)
		_ = os.WriteFile(path, []byte(text), 0o600)
		if is, err := identify(path); err != nil || is.build != buildOf(7) || is.sum != sumOf([]byte(text)) {
			t.Errorf("at %d: %+v, %v", at, is, err)
		}
	}
	_ = os.WriteFile(path, []byte("nodes-agent-build:x"), 0o600)
	if is, err := identify(path); err != nil || is.build != is.sum {
		t.Errorf("without a mark: %+v, %v", is, err)
	}
}

func TestTheRealDisk(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := (disk{}).Replace(a, 0o755, bytesOf([]byte("one"))); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(a); err != nil || info.Mode().Perm() != 0o755 {
		t.Error(info, err)
	}
	if err := (disk{}).Replace(b, 0o644, copyOf(a)); err != nil {
		t.Error(err)
	}
	if err := (disk{}).Rename(b, a); err != nil {
		t.Error(err)
	}
	for range 2 { // one that is not there is no error
		if err := (disk{}).Remove(a); err != nil || exists(a) || exists(b) {
			t.Error(err)
		}
	}
	if exists(a + statefile.TempSuffix) {
		t.Error("something is left")
	}
}

// The commands as they really run.
func TestTheRealCommands(t *testing.T) {
	bin := t.TempDir()
	script := func(name, text string) string {
		path := filepath.Join(bin, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+text+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if out, code, err := program(t.Context(), script("a", `echo "$1 $2"; exit 2`), "unit", "update"); out != "unit update\n" || code != 2 || err != nil {
		t.Errorf("%q, %d, %v", out, code, err)
	}
	if out, _, err := program(t.Context(), script("b", `head -c 1000000 /dev/zero`)); len(out) != 64<<10 || err != nil {
		t.Errorf("%d bytes, %v", len(out), err)
	}
	for name, path := range map[string]string{"killed": script("c", "kill -9 $$"), "missing": filepath.Join(bin, "x")} {
		if _, _, err := program(t.Context(), path); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	script("systemctl", `[ "$1" = is-active ] && { echo inactive; exit 3; }; echo "MainPID=7"; echo "NRestarts=2"; echo "ActiveState=active"`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	u := &updater{Options: Options{}.withDefaults()}
	if p, err := u.look(t.Context(), "x"); err != nil || p != (process{active: "active", pid: 7, restarts: 2}) {
		t.Errorf("%+v, %v", p, err)
	}
	if out, err := u.Systemctl(t.Context(), "is-active", "x"); out != "inactive\n" || err == nil {
		t.Errorf("%q, %v", out, err)
	}
	script("systemctl", `echo MainPID=0; echo ActiveState=inactive`) // an old one knows no NRestarts
	if p, err := u.look(t.Context(), "x"); err != nil || !p.stopped() || p.restarts != -1 {
		t.Errorf("%+v, %v", p, err)
	}
	script("systemctl", `echo`)
	if _, err := u.look(t.Context(), "x"); err == nil {
		t.Error("nothing is taken for a state")
	}
}

func TestOneLine(t *testing.T) {
	if got := oneLine("a\nb\t\x00c  d\xff "); got != "a b c d" {
		t.Errorf("%q", got)
	}
	if got := []rune(oneLine(strings.Repeat("ü", 300))); len(got) != 200 {
		t.Error(len(got))
	}
}
