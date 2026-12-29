package engine_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// Docker has a directory volume mounted once for all containers. Seen with Docker 29.7.2 (nodes-96): after the directory was replaced, the next container does not start before the last one
// with the old mount has ended.
func TestADirectoryVolumeStaysMountedWhileAContainerRuns(t *testing.T) {
	d := enginetest.New(t)
	d.Load("app:1", enginetest.Image{})
	c := engine.New(d.Socket)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	d.SetDirectories("/srv/data")
	_, err := c.CreateDirectoryVolume(t.Context(), "data", "/srv/data", nil)
	must(err)
	for _, name := range []string{"reader", "writer"} {
		_, _, err := c.Create(t.Context(), engine.Spec{Name: name, Image: "app:1", Mounts: []engine.Mount{{Volume: "data", Target: "/data"}}})
		must(err)
	}
	starts := func(name string) error { _, err := c.Start(t.Context(), name); return err }
	must(starts("reader"))
	must(starts("writer"))
	_, err = c.Stop(t.Context(), "writer", 0)
	must(err)
	d.ReplaceDirectory("/srv/data")
	if err := starts("writer"); err == nil || !strings.Contains(err.Error(), "no such file or directory") {
		t.Errorf("it started on a directory that is gone: %v", err)
	}
	must(c.Remove(t.Context(), "reader", engine.Removal{Force: true}))
	must(starts("writer"))
}
