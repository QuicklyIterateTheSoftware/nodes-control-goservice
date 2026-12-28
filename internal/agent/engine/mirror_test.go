package engine_test

import (
	"slices"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

func TestRenameAndTop(t *testing.T) {
	d, c := setup(t)
	d.Load("debian:12", enginetest.Image{})
	id := create(t, c, engine.Spec{Name: "one", Image: "debian:12"})
	create(t, c, engine.Spec{Name: "two", Image: "debian:12"})
	check(t, "a name that is taken", c.Rename(t.Context(), id, "two"), engine.IsConflict)
	check(t, "nobody", c.Rename(t.Context(), "nobody", "three"), engine.IsNoContainer)
	if err := c.Rename(t.Context(), id, "three"); err != nil || inspect(t, c, id).Name != "three" {
		t.Error(err)
	}

	_, err := c.Top(t.Context(), id, "pid,args")
	check(t, "one that does not run", err, engine.IsConflict)
	start(t, c, id)
	d.SetProcesses("three", []string{"1", "sleep 1 2"})
	if rows, err := c.Top(t.Context(), id, "pid,args"); err != nil || len(rows) != 1 || !slices.Equal(rows[0], []string{"1", "sleep 1 2"}) {
		t.Errorf("%q, %v", rows, err)
	}
	if rows, err := c.Top(t.Context(), id, "pid,ppid,args"); err == nil { // a column is missing in the answer
		t.Errorf("%q", rows)
	}
}

func TestAVolumeThatIsADirectory(t *testing.T) {
	d, c := setup(t)
	d.Load("debian:12", enginetest.Image{})
	for range 2 {
		if v, err := c.CreateDirectoryVolume(t.Context(), "data", "/srv/data", nil); err != nil || v.Directory != "/srv/data" {
			t.Errorf("%+v, %v", v, err)
		}
	}
	if v, err := c.CreateDirectoryVolume(t.Context(), "data", "/srv/other", nil); err != nil || v.Directory != "/srv/data" {
		t.Errorf("%+v, %v", v, err)
	}
	if v, err := c.CreateVolume(t.Context(), "own", nil); err != nil || v.Directory != "" {
		t.Errorf("%+v, %v", v, err)
	}
	id := create(t, c, engine.Spec{Name: "one", Image: "debian:12", Mounts: []engine.Mount{{Volume: "data", Target: "/data", NoCopy: true}}})
	if m := inspect(t, c, id).Mounts; len(m) != 1 || m[0].Name != "data" {
		t.Errorf("%+v", m)
	}

	d.AddNetwork("net", "10.9.0.0/24")
	if n, err := c.Network(t.Context(), "net"); err != nil {
		t.Error(err)
	} else if at, ok := n.Gateway(); !ok || at.String() != "10.9.0.1" {
		t.Errorf("%s", at)
	}
	if _, ok := (engine.Network{}).Gateway(); ok {
		t.Error("a gateway of nothing")
	}
}
