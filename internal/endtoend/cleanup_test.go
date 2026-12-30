package endtoend

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

// cleanupOf is what the agent of a node found and removed, as a consumer sees it. The overview leaves out Found and Removals.
type cleanupOf struct {
	Remove           bool
	UnusedForSeconds int64
	Node             struct{ Target string }
	LookedAt         *time.Time
	DueCount         int64
	DueBytes         int64
	Others           *struct {
		Mirrored, Foreign struct{ Count, SizeBytes int64 }
	}
	Removed, Failed int64
	FreedBytes      int64
	LastRemovedAt   *time.Time
	Found           []struct{ Kind, Name, State string }
	Removals        []struct {
		Kind, Name string
		FreedBytes *int64
		Problem    *string
	}
}

// state is that of a found image, "" when it is not found.
func (c cleanupOf) state(image string) string {
	for _, f := range c.Found {
		if f.Kind == "image" && f.Name == image {
			return f.State
		}
	}
	return ""
}

func (n *node) cleanup() (c cleanupOf) {
	n.w.t.Helper()
	n.w.ask(200, "GET", "/nodes/api/nodes/"+n.name+"/cleanup", nil, &c)
	return c
}

// cleanups is the overview, with the settings in its only node.
func (w *world) cleanups() cleanupOf {
	w.t.Helper()
	var all struct {
		Remove           bool
		UnusedForSeconds int64
		Nodes            []cleanupOf
	}
	w.ask(200, "GET", "/nodes/api/cleanups", nil, &all)
	if len(all.Nodes) != 1 {
		w.t.Fatalf("%+v", all)
	}
	c := all.Nodes[0]
	c.Remove, c.UnusedForSeconds = all.Remove, all.UnusedForSeconds
	return c
}

// looks lets twenty minutes pass, which is the most that one look counts, and waits until the service knows of a look after them.
func (n *node) looks() cleanupOf {
	n.w.t.Helper()
	since := n.w.now().Add(20 * time.Minute).Truncate(time.Second)
	n.w.later(20 * time.Minute)
	var c cleanupOf
	n.w.until(n.name+" has looked", func() bool {
		c = n.cleanup()
		return c.LookedAt != nil && !c.LookedAt.Before(since)
	})
	return c
}

// listed waits until the agent has a list with these settings. Before that no time may pass for it: the newest image stays only seven times as long.
func (n *node) listed(remove bool, unusedFor time.Duration) {
	n.w.t.Helper()
	want := fmt.Sprintf(`"cleanup":{"remove":%t,"unusedForSeconds":%d,`, remove, int64(unusedFor.Seconds()))
	n.w.until(n.name+" has the new settings", func() bool {
		raw, err := os.ReadFile(filepath.Join(n.path("own"), "wanted.list"))
		return err == nil && strings.Contains(string(raw), want)
	})
}

func (n *node) deletes() (out []string) {
	for _, c := range n.d.Calls() {
		if strings.HasPrefix(c, http.MethodDelete+" ") {
			out = append(out, c)
		}
	}
	return out
}

func TestUnusedImagesAreReportedAndThenRemoved(t *testing.T) {
	const (
		repository = "registry.qits.example.org/qits/app"
		due        = repository + ":2026.1227.53917"
		used       = repository + ":2026.1227.92047"
		newest     = repository + ":2026.1227.101205" // as text it would be the oldest
		mirrored   = "registry.qits.example.org/library/postgres:17"
		persons    = "holiday-photos:1"
		own        = "holiday-volume" // a volume of the person, which no container uses
	)
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 4000, func(d *enginetest.Engine) {
		for _, name := range []string{due, used, newest} {
			d.Load(name, enginetest.Image{Layers: []int64{4000, 711}})
		}
		d.Load(mirrored, enginetest.Image{Layers: []int64{500}})
		d.Load(persons, enginetest.Image{Layers: []int64{300}})
	})
	docker := engine.New(alpha.d.Socket)
	if _, err := docker.CreateVolume(t.Context(), own, nil); err != nil {
		t.Fatal(err)
	}
	w.put(201, one, request(used, 500, withVolume))
	volume := w.reaches(one, "running", 1).Volumes[0].DockerName
	running := alpha.of(one)

	// This service only wants to know, as with QITS_NODES_CLEANUP=report.
	c := alpha.looks()
	if c.Remove || c.UnusedForSeconds != 86400 || c.state(due) != "waiting" || c.state(used) != "in-use" || c.state(newest) != "newest" || len(c.Found) != 3 {
		t.Errorf("%+v", c)
	}

	// Also what is due stays then.
	w.redeploy(func(n *nodes.Nodes) { n.UnusedImagesFor = time.Hour })
	alpha.listed(false, time.Hour)
	w.until("the image is due", func() bool { c = alpha.looks(); return c.state(due) == "due" })
	c = alpha.looks()
	for _, c := range []cleanupOf{c, w.cleanups()} {
		if c.Remove || c.UnusedForSeconds != 3600 || c.Node.Target != "alpha" || c.DueCount != 1 || c.DueBytes != 4711 || c.Removed != 0 || c.FreedBytes != 0 || c.Failed != 0 {
			t.Errorf("%+v", c)
		}
		if o := c.Others; o == nil || o.Mirrored.Count != 1 || o.Mirrored.SizeBytes != 500 || o.Foreign.Count != 1 || o.Foreign.SizeBytes != 300 {
			t.Errorf("%+v", o)
		}
	}
	if len(c.Found) != 3 || len(c.Removals) != 0 {
		t.Errorf("%+v", c)
	}
	if d := alpha.deletes(); len(d) != 0 {
		t.Errorf("only a report was asked for, and there was %q", d)
	}

	w.redeploy(func(n *nodes.Nodes) { n.UnusedImagesFor, n.RemoveUnused = time.Hour, true })
	alpha.listed(true, time.Hour)
	w.until("the image is removed", func() bool { return alpha.looks().Removed == 1 }) // a removal follows a look
	c = alpha.looks()
	for _, c := range []cleanupOf{c, w.cleanups()} {
		if !c.Remove || c.DueCount != 0 || c.DueBytes != 0 || c.Removed != 1 || c.FreedBytes != 4711 || c.Failed != 0 || c.LastRemovedAt == nil {
			t.Errorf("%+v", c)
		}
	}
	if len(c.Removals) != 1 || c.Removals[0].Kind != "image" || c.Removals[0].Name != due || c.Removals[0].Problem != nil || c.Removals[0].FreedBytes == nil || *c.Removals[0].FreedBytes != 4711 {
		t.Errorf("%+v", c.Removals)
	}
	if c.state(due) != "" || c.state(used) != "in-use" || c.state(newest) != "newest" || len(c.Found) != 2 {
		t.Errorf("%+v", c.Found)
	}

	// Nothing else is gone.
	if d := alpha.deletes(); !slices.Equal(d, []string{"DELETE /images/" + due}) {
		t.Errorf("%q", d)
	}
	if alpha.d.ImageID(due) != "" {
		t.Error("the image is there")
	}
	for _, name := range []string{used, newest, mirrored, persons} {
		if alpha.d.ImageID(name) == "" {
			t.Errorf("%s is gone", name)
		}
	}
	for _, name := range []string{volume, own} {
		if _, ok := alpha.volume(name); !ok {
			t.Errorf("the volume %s is gone", name)
		}
	}
	alpha.same(running)

	// The name of the person's image has not even left the machine.
	for place, text := range map[string]string{"the answers": w.answers.String(), "what alpha sent": alpha.line.said.String(), "the log of the service": w.Log.String()} {
		if strings.Contains(text, "holiday-photos") {
			t.Errorf("the person's image is in %s", place)
		}
	}
}

type runOf struct {
	ID, State, AskedBy string
	DryRun             bool
	UnusedForSeconds   int64
	DueCount, DueBytes int64
	Removed, Failed    int64
	FreedBytes         int64
	LookedAt, EndedAt  *time.Time
	Problem            *string
	Things             []struct{ Kind, Name string }
}

func TestSomebodyAsksForACleanup(t *testing.T) {
	const (
		repository = "registry.qits.example.org/qits/app"
		small      = repository + ":2026.1227.1"
		large      = repository + ":2026.1227.2"
		used       = repository + ":2026.1227.3"
		newest     = repository + ":2026.1227.4"
		persons    = "holiday-photos:1"
	)
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 4000, func(d *enginetest.Engine) {
		for i, name := range []string{small, large, used, newest} {
			d.Load(name, enginetest.Image{Layers: []int64{4000, int64(100 * (i + 1))}})
		}
		d.Load(persons, enginetest.Image{Layers: []int64{300}})
	})
	w.redeploy(func(n *nodes.Nodes) { n.RemoveUnused = true })
	alpha.listed(true, 24*time.Hour)
	w.put(201, one, request(used, 500, withVolume))
	volume := w.reaches(one, "running", 1).Volumes[0].DockerName
	running := alpha.of(one)
	for range 4 { // each counts 20 minutes at most, and the first ones may have come before the images were unused
		alpha.looks()
	}

	path := "/nodes/api/nodes/alpha/cleanup/runs"
	var dry runOf
	w.ask(200, "POST", path, nil, &dry)
	if !dry.DryRun || dry.State != "done" || dry.UnusedForSeconds != 3600 || len(dry.Things) != 2 || dry.Things[0].Name != large || dry.Things[1].Name != small || dry.DueCount != 2 || dry.LookedAt == nil || dry.EndedAt == nil {
		t.Fatalf("%+v", dry)
	}
	if d := alpha.deletes(); len(d) != 0 {
		t.Fatalf("a dry run has removed %q", d)
	}

	var real runOf
	w.ask(200, "POST", path, map[string]any{"dryRun": false, "unusedFor": "1h"}, &real)
	if real.DryRun || real.State != "running" && real.State != "done" || len(real.Things) != 2 || real.ID == dry.ID {
		t.Errorf("%+v", real)
	}
	var all struct{ Runs []runOf }
	w.until("the run is through", func() bool {
		w.ask(200, "GET", path, nil, &all)
		return all.Runs[0].EndedAt != nil
	})
	if r := all.Runs[0]; len(all.Runs) != 2 || r.ID != real.ID || r.State != "done" || r.Removed != 2 || r.Failed != 0 || r.FreedBytes != dry.DueBytes || r.AskedBy == "" || r.Problem != nil {
		t.Errorf("%+v", all)
	}
	if d := alpha.deletes(); !slices.Equal(d, []string{"DELETE /images/" + large, "DELETE /images/" + small}) {
		t.Errorf("%q", d)
	}
	alpha.same(running)
	if _, ok := alpha.volume(volume); !ok {
		t.Error("its volume is gone")
	}

	// A new start of the agent repeats nothing, and the day counts again for the rest.
	alpha.stop()
	alpha.start()
	c := alpha.looks()
	if c.UnusedForSeconds != 86400 || c.Removed != 2 || c.state(newest) != "newest" || len(alpha.deletes()) != 2 {
		t.Errorf("%+v %q", c, alpha.deletes())
	}
	for _, name := range []string{used, newest, persons} {
		if alpha.d.ImageID(name) == "" {
			t.Errorf("%s is gone", name)
		}
	}
}
