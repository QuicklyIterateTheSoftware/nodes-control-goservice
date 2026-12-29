package steps

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

func runContainer(t *testing.T, d *enginetest.Engine, client *engine.Client, name string, labels map[string]string, procs ...[]string) string {
	t.Helper()
	d.Load("app:1", enginetest.Image{})
	id, _, err := client.Create(t.Context(), engine.Spec{Name: name, Image: "app:1", Labels: labels})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Start(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if len(procs) > 0 {
		d.SetProcesses(name, procs...)
	}
	return id
}

func TestBusy(t *testing.T) {
	daemon := []string{"10", "1", "S", StepDaemon}
	child := []string{"11", "10", "R", "mvn verify"}
	shell := []string{"1", "0", "Ss", "/sbin/docker-init -- /bin/sh"}

	t.Run("idle when no containers", func(t *testing.T) {
		d := enginetest.New(t)
		if got := Busy(t.Context(), engine.New(d.Socket)); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("image build lease is busy", func(t *testing.T) {
		d := enginetest.New(t)
		c := engine.New(d.Socket)
		runContainer(t, d, c, "builder", map[string]string{labelLease: "lease-42", labelSlotType: slotImageBuild})
		if got := Busy(t.Context(), c); got != "the image build of lease lease-42 runs" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("release lease with step-daemon child is busy", func(t *testing.T) {
		d := enginetest.New(t)
		c := engine.New(d.Socket)
		runContainer(t, d, c, "rel-1", map[string]string{labelLease: "lease-1", labelSlotType: slotRelease}, daemon, child)
		if got := Busy(t.Context(), c); got != "a step runs in rel-1" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("release lease idle with only step-daemon", func(t *testing.T) {
		d := enginetest.New(t)
		c := engine.New(d.Socket)
		runContainer(t, d, c, "rel-idle", map[string]string{labelLease: "lease-1", labelSlotType: slotRelease}, shell, daemon)
		if got := Busy(t.Context(), c); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("release lease with empty slot-type and stray process is busy", func(t *testing.T) {
		d := enginetest.New(t)
		c := engine.New(d.Socket)
		runContainer(t, d, c, "rel-legacy", map[string]string{labelLease: "lease-2"}, shell, []string{"20", "1", "S", "make build"})
		if got := Busy(t.Context(), c); got != "a process without a step daemon runs in rel-legacy" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("workspace lease is ignored", func(t *testing.T) {
		d := enginetest.New(t)
		c := engine.New(d.Socket)
		runContainer(t, d, c, "ws-1", map[string]string{labelLease: "lease-ws", labelSlotType: "WORKSPACE"}, daemon, child)
		if got := Busy(t.Context(), c); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("nodes container with step-daemon child is busy", func(t *testing.T) {
		d := enginetest.New(t)
		c := engine.New(d.Socket)
		runContainer(t, d, c, "node-job", map[string]string{labelNode: "c1"}, daemon, child)
		if got := Busy(t.Context(), c); got != "a step runs in node-job" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("nodes container without step-daemon is ignored", func(t *testing.T) {
		d := enginetest.New(t)
		c := engine.New(d.Socket)
		runContainer(t, d, c, "node-app", map[string]string{labelNode: "c2"}, shell, []string{"20", "1", "S", "java -jar app.jar"})
		if got := Busy(t.Context(), c); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("unrelated container is ignored", func(t *testing.T) {
		d := enginetest.New(t)
		c := engine.New(d.Socket)
		runContainer(t, d, c, "other", map[string]string{"app": "foo"}, daemon, child)
		if got := Busy(t.Context(), c); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("docker list error counts as busy", func(t *testing.T) {
		client := &engine.Client{Socket: filepath.Join(t.TempDir(), "missing.sock"), Timeout: time.Second}
		got := Busy(t.Context(), client)
		if !strings.HasPrefix(got, "it is not known what runs: ") {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("docker top error counts as busy", func(t *testing.T) {
		d := enginetest.New(t)
		c := engine.New(d.Socket)
		id := runContainer(t, d, c, "rel-err", map[string]string{labelLease: "lease-3", labelSlotType: slotRelease}, daemon)
		d.Fail("GET", "/containers/"+id+"/top", http.StatusInternalServerError, "daemon overloaded")
		got := Busy(t.Context(), c)
		if !strings.HasPrefix(got, "it is not known what runs in rel-err: ") {
			t.Fatalf("got %q", got)
		}
	})
}

func TestStep(t *testing.T) {
	shell := []string{"1", "0", "Ss", "/sbin/docker-init -- /bin/sh"}
	daemon := []string{"7", "1", "Sl", StepDaemon}
	for name, c := range map[string]struct {
		rows         [][]string
		strict, open string
	}{
		"idle":             {[][]string{shell, daemon}, "", ""},
		"a step":           {[][]string{daemon, {"9", "7", "R", "git fetch"}}, "a step", "a step"},
		"a zombie":         {[][]string{daemon, {"9", "7", "Z", "git"}}, "", ""},
		"left by a step":   {[][]string{daemon, {"9", "1", "S", "gradle"}}, "", ""},
		"kept open":        {[][]string{{"5", "1", "S", KeepsOpen}}, "", ""},
		"without a daemon": {[][]string{shell, {"9", "1", "S", "make"}}, "a process without a step daemon", ""},
		"threads are left": {[][]string{daemon, {"9", "7", "Zl", "git"}}, "a step", "a step"},
		"short row":        {[][]string{{"1", "0"}}, "", ""},
	} {
		if strict, open := Step(c.rows, true), Step(c.rows, false); strict != c.strict || open != c.open {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", name, strict, open, c.strict, c.open)
		}
	}
}
