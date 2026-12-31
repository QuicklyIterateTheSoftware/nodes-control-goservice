package server_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestTheVolumesOfAContainerThatWasGivenUp(t *testing.T) {
	e := testkit.Start(t)
	e.Nodes.OrphanVolumesFor = 24 * time.Hour
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	work := map[string]any{"volumes": []any{map[string]any{"name": "work", "path": "/work"}}}
	put(t, e, cid(1), request(100, nil))
	seedLegacyContainerVolume(t, e, testkit.ID(1), cid(1), cid(91), "work", "/work", "tests")
	volume := view(t, e, cid(1)).Volumes[0]
	put(t, e, cid(2), request(100, nil))
	seedLegacyContainerVolume(t, e, testkit.ID(1), cid(2), cid(92), "work", "/work", "tests")
	kept := view(t, e, cid(2)).Volumes[0]
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil), reported(cid(2), 1, "running", nil)}
	alpha.volumes = []any{reportedVolume(volume.ID, volume.DockerName), reportedVolume(kept.ID, kept.DockerName)}
	alpha.report(t)
	if o := orphansOf(t, e); len(o) != 0 {
		t.Fatalf("%+v", o)
	}
	given := e.Clock.Now()
	e.Must(t, testkit.Admin, "DELETE", containersPath+"/"+cid(1), nil, nil)
	check := func(state string) {
		t.Helper()
		o := orphansOf(t, e)
		if len(o) != 1 || o[0].Kind != "volume" || o[0].ID != volume.ID || o[0].Name != "work" || o[0].Node.Target != "alpha" || str(o[0].Consumer) != "tests" ||
			o[0].State != state || !o[0].Since.Equal(given) || o[0].DeleteAt == nil || !o[0].DeleteAt.Equal(given.Add(24*time.Hour)) {
			t.Errorf("%+v", o)
		}
	}
	check("kept") // while its container still ends
	alpha.take(t)
	alpha.containers = []any{reported(cid(2), 1, "running", nil)}
	alpha.report(t)
	check("kept")

	// A new container cannot request Docker volumes, and the ended id is used up while something of it is left.
	refusedContainer(t, e, "ended", cid(1), request(100, nil))
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", containersPath+"/"+cid(3), request(100, work))
	check("kept")

	clean := func() {
		t.Helper()
		if err := e.Nodes.CleanUp(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	revision := workload(t, e)
	e.Clock.Add(24*time.Hour - time.Second)
	clean()
	if list := alpha.take(t); len(list.Removals) != 0 || workload(t, e) != revision {
		t.Fatalf("too early: %+v", list.Removals)
	}
	e.Clock.Add(time.Second)
	clean()
	clean()
	if list := alpha.take(t); len(list.Removals) != 1 || list.Removals[0].ID != volume.ID || list.Removals[0].Kind != "volume" || workload(t, e) != revision+1 {
		t.Fatalf("due: %+v", list.Removals)
	}
	check("removing")
	alpha.volumes = []any{reportedVolume(kept.ID, kept.DockerName)}
	alpha.report(t)
	if o := orphansOf(t, e); len(o) != 0 {
		t.Errorf("%+v", o)
	}
	if list := alpha.take(t); len(list.Removals) != 0 {
		t.Errorf("%+v", list.Removals)
	}
}

// A database that has lost its entries: nothing is removed by itself, however old it gets, and everything is listed.
func TestALostDatabaseLeavesEverythingAlone(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(100, nil))
	seedLegacyContainerVolume(t, e, testkit.ID(1), cid(1), cid(91), "work", "/work", "tests")
	volume := view(t, e, cid(1)).Volumes[0]
	put(t, e, cid(2), request(100, nil))
	alpha.take(t)
	shared := reportedVolume(cid(50), "qits_m2")
	shared["shared"] = true
	alpha.containers = []any{reported(cid(1), 4, "running", map[string]any{"memoryUsedBytes": 3000 * mebi}), reported(cid(2), 1, "exited", nil), reported(cid(3), 1, "gone", nil)}
	alpha.volumes = []any{reportedVolume(volume.ID, volume.DockerName), shared}
	for _, table := range []string{"container", "container_volume", "docker_agent", "reported_container", "reported_volume"} {
		e.Exec(t, "DELETE FROM "+table)
	}
	e.Exec(t, "UPDATE workload SET revision = 0")
	seen := e.Clock.Now()
	alpha.report(t)
	e.Clock.Add(10000 * time.Hour)
	if err := e.Nodes.CleanUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	if list := alpha.take(t); len(list.Containers) != 0 || len(list.Removals) != 0 {
		t.Fatalf("%+v", list)
	}
	alpha.measures(t, 4000, 3000)
	alpha.report(t)
	o := orphansOf(t, e)
	if len(o) != 3 || o[0].ID != cid(1) || o[0].State != "running" || o[1].ID != cid(2) || o[1].State != "stopped" || o[2].ID != volume.ID || o[2].State != "kept" {
		t.Fatalf("%+v", o)
	}
	for _, x := range o {
		if x.DeleteAt != nil || !x.Since.Equal(seen) {
			t.Errorf("%+v", x)
		}
	}

	// The consumer asks for one again: it goes on where it was, with the memory that it has.
	refusedContainer(t, e, "no-space", cid(1), request(4001, nil))
	c := put(t, e, cid(1), request(4000, nil))
	if c.Generation != 5 || len(orphansOf(t, e)) != 2 {
		t.Errorf("%+v orphans=%+v", c, orphansOf(t, e))
	}

	// The other one is removed by hand.
	path := "/nodes/api/orphans/alpha/container/"
	e.Refused(t, 404, "unknown-orphan", testkit.Admin, "DELETE", path+cid(1), nil) // is none now
	e.Refused(t, 404, "unknown-orphan", testkit.Admin, "DELETE", path+cid(9), nil)
	e.Refused(t, 404, "unknown-orphan", testkit.Admin, "DELETE", "/nodes/api/orphans/alpha/volume/"+cid(50), nil) // shared
	e.Refused(t, 404, "unknown-node", testkit.Admin, "DELETE", "/nodes/api/orphans/beta/container/"+cid(2), nil)
	e.Refused(t, 400, "invalid-request", testkit.Admin, "DELETE", "/nodes/api/orphans/alpha/image/"+cid(2), nil)
	var removed orphan
	for range 2 {
		if status, _, raw := e.Call(t, testkit.Admin, "DELETE", path+cid(2), nil); status != 202 {
			t.Fatalf("%d %s", status, raw)
		}
	}
	removed = orphansOf(t, e)[0]
	if removed.State != "removing" || removed.ID != cid(2) {
		t.Errorf("%+v", removed)
	}
	refusedContainer(t, e, "ended", cid(2), request(100, nil))
	if list := alpha.take(t); len(list.Removals) != 1 || list.Removals[0].Kind != "container" || list.Removals[0].ID != cid(2) {
		t.Errorf("%+v", list.Removals)
	}
	alpha.containers = []any{reported(cid(1), 5, "running", nil)}
	alpha.volumes = []any{shared}
	alpha.report(t)
	if n := count(t, e, "orphan_removal"); n != 0 || len(orphansOf(t, e)) != 0 {
		t.Errorf("%d removals, %+v", n, orphansOf(t, e))
	}
}

// Somebody removes the volume of a container that was given up before its time.
func TestAnOrphanVolumeIsRemovedByHand(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(100, nil))
	seedLegacyContainerVolume(t, e, testkit.ID(1), cid(1), cid(91), "work", "/work", "tests")
	volume := view(t, e, cid(1)).Volumes[0]
	alpha.take(t)
	path := "/nodes/api/orphans/alpha/volume/" + volume.ID
	e.Refused(t, 404, "unknown-orphan", testkit.Admin, "DELETE", path, nil) // it belongs to a container
	e.Must(t, testkit.Admin, "DELETE", containersPath+"/"+cid(1), nil, nil)
	var o orphan
	e.Must(t, testkit.Admin, "DELETE", path, nil, &o)
	if o.State != "removing" || o.DeleteAt == nil || !o.DeleteAt.Equal(e.Clock.Now().Add(7*24*time.Hour)) {
		t.Errorf("%+v", o)
	}
	if list := alpha.take(t); len(list.Removals) != 1 || list.Removals[0].ID != volume.ID {
		t.Errorf("%+v", list.Removals)
	}
}
