package nodes_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestCleanupSwarmContainerNetworks(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "mgr", "wrk")
	e.Join(t, "mgr", "mgr")
	e.Join(t, "wrk", "wrk")

	mgrAgent, err := e.Nodes.Authenticate(t.Context(), testkit.Sign(t, "mgr", e.Claims(testkit.ID(1))), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	wrkAgent, err := e.Nodes.Authenticate(t.Context(), testkit.Sign(t, "wrk", e.Claims(testkit.ID(2))), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}

	const (
		swarmID = "swarm106abcdef0123456789"
		mgrSID  = "mgrnode10600000000000001"
		wrkSID  = "wrknode10600000000000002"
		extSID  = "extnode10600000000000003"
	)
	strPtr := func(s string) *string { return &s }

	reportMgr := func(swarmNodes []apigen.ReportedSwarmNode, containerNets []string) {
		t.Helper()
		_, err := e.Nodes.ReportContainers(t.Context(), mgrAgent, apigen.AgentContainerReport{
			AgentVersion:      testkit.AgentVersion,
			SealingKey:        testkit.Key("mgr-seal"),
			Revision:          0,
			Docker:            &apigen.DockerEngine{Version: "29.1", Swarm: apigen.DockerSwarmManager, Architecture: "amd64", SwarmNodeID: strPtr(mgrSID)},
			Containers:        []apigen.ReportedContainer{},
			Volumes:           []apigen.ReportedVolume{},
			VolumeNames:       []string{},
			ContainerNetworks: containerNets,
			TaskContainers:    []apigen.TaskContainer{},
			Swarm: &apigen.ReportedSwarm{
				ID:          swarmID,
				Managers:    1,
				Nodes:       swarmNodes,
				UpstreamDns: []string{"192.0.2.53"},
				Unmanaged:   []apigen.ReportedUnmanagedService{},
				Services:    []apigen.ReportedService{},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	reportWrk := func(docker *apigen.DockerEngine, containerNets []string) {
		t.Helper()
		_, err := e.Nodes.ReportContainers(t.Context(), wrkAgent, apigen.AgentContainerReport{
			AgentVersion:      testkit.AgentVersion,
			SealingKey:        testkit.Key("wrk-seal"),
			Revision:          0,
			Docker:            docker,
			Containers:        []apigen.ReportedContainer{},
			Volumes:           []apigen.ReportedVolume{},
			VolumeNames:       []string{},
			ContainerNetworks: containerNets,
			TaskContainers:    []apigen.TaskContainer{},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	wrkDocker := &apigen.DockerEngine{Version: "29.1", Swarm: apigen.DockerSwarmWorker, Architecture: "amd64", SwarmNodeID: strPtr(wrkSID)}
	twoNodes := []apigen.ReportedSwarmNode{
		{ID: mgrSID, Hostname: "mgr.example.org", Role: "manager", State: "ready", Availability: "active"},
		{ID: wrkSID, Hostname: "wrk.example.org", Role: "worker", State: "ready", Availability: "active"},
	}

	wanted := func() *nodes.TaggedWanted {
		t.Helper()
		w, err := e.Nodes.Wanted(t.Context(), mgrAgent, "", 0)
		if err != nil || w == nil {
			t.Fatalf("Wanted: %v %v", w, err)
		}
		return w
	}

	// 1. Both nodes report with upgraded agents and empty containerNetworks [].
	reportMgr(twoNodes, []string{})
	reportWrk(wrkDocker, []string{})
	w := wanted()
	if w.List.Cleanup.Networks == nil || len(w.List.Cleanup.Networks) != 0 || w.List.Cleanup.KeepNetworks != nil {
		t.Fatalf("expected empty networks and nil keepNetworks, got %+v", w.List.Cleanup)
	}
	revBefore := w.List.Revision

	// 2. Worker reports a stopped container on "app-overlay" while manager is long-polling Wanted:
	//    long-poll wakes up without bumping wanted_revision, and includes "app-overlay" in Cleanup.Networks.
	type wakeRes struct {
		w   *nodes.TaggedWanted
		err error
	}
	woke := make(chan wakeRes, 1)
	go func() {
		got, err := e.Nodes.Wanted(t.Context(), mgrAgent, w.Tag, 5*time.Second)
		woke <- wakeRes{got, err}
	}()
	time.Sleep(50 * time.Millisecond)
	reportWrk(wrkDocker, []string{"app-overlay", "net-id-123"})
	select {
	case res := <-woke:
		if res.err != nil || res.w == nil {
			t.Fatalf("Wanted wake failed: %v %v", res.w, res.err)
		}
		w = res.w
	case <-time.After(3 * time.Second):
		t.Fatal("Wanted long-poll did not wake when worker containerNetworks changed")
	}
	if w.List.Revision != revBefore {
		t.Errorf("wanted_revision bumped unexpectedly: got %d, want %d", w.List.Revision, revBefore)
	}
	if !slices.Equal(w.List.Cleanup.Networks, []string{"app-overlay", "net-id-123"}) || w.List.Cleanup.KeepNetworks != nil {
		t.Errorf("got networks=%q keep=%v", w.List.Cleanup.Networks, w.List.Cleanup.KeepNetworks)
	}

	// 3. Worker destroys the container -> networks empty again.
	reportWrk(wrkDocker, []string{})
	w = wanted()
	if len(w.List.Cleanup.Networks) != 0 || w.List.Cleanup.KeepNetworks != nil {
		t.Errorf("after destroy: networks=%q keep=%v", w.List.Cleanup.Networks, w.List.Cleanup.KeepNetworks)
	}

	// 4. Worker goes silent (> dockerFresh) -> KeepNetworks becomes true.
	e.Clock.Add(2 * time.Minute)
	reportMgr(twoNodes, []string{})
	w = wanted()
	if w.List.Cleanup.KeepNetworks == nil || !*w.List.Cleanup.KeepNetworks {
		t.Errorf("expected keepNetworks=true when worker is silent, got %+v", w.List.Cleanup)
	}

	// 5. Worker comes back -> KeepNetworks returns to nil.
	reportWrk(wrkDocker, []string{})
	w = wanted()
	if w.List.Cleanup.KeepNetworks != nil {
		t.Errorf("expected keepNetworks=nil after worker returns, got %+v", w.List.Cleanup)
	}

	// 6. Worker reports Docker down (Docker: nil) -> wakes Wanted and sets KeepNetworks=true.
	go func() {
		got, err := e.Nodes.Wanted(t.Context(), mgrAgent, w.Tag, 5*time.Second)
		woke <- wakeRes{got, err}
	}()
	time.Sleep(50 * time.Millisecond)
	reportWrk(nil, nil)
	select {
	case res := <-woke:
		if res.err != nil || res.w == nil {
			t.Fatalf("Wanted wake on Docker down failed: %v %v", res.w, res.err)
		}
		w = res.w
	case <-time.After(3 * time.Second):
		t.Fatal("Wanted long-poll did not wake when worker Docker went down")
	}
	if w.List.Cleanup.KeepNetworks == nil || !*w.List.Cleanup.KeepNetworks {
		t.Errorf("expected keepNetworks=true when worker Docker is down, got %+v", w.List.Cleanup)
	}

	// 7. Worker is an older agent (omits containerNetworks -> nil) -> KeepNetworks=true.
	reportWrk(wrkDocker, nil)
	w = wanted()
	if w.List.Cleanup.KeepNetworks == nil || !*w.List.Cleanup.KeepNetworks {
		t.Errorf("expected keepNetworks=true for old worker agent, got %+v", w.List.Cleanup)
	}

	// 8. Acting manager itself is also an older agent (containerNetworks == nil) while worker cannot be asked:
	//    falling back to Networks=nil and KeepNetworks=nil so the old manager keeps all networks.
	reportMgr(twoNodes, nil)
	w = wanted()
	if w.List.Cleanup.Networks != nil || w.List.Cleanup.KeepNetworks != nil {
		t.Errorf("expected rolling-upgrade fallback networks=nil keep=nil for old manager, got %+v", w.List.Cleanup)
	}

	// 9. Upgraded manager + upgraded worker + third unmanaged swarm node -> KeepNetworks=true.
	reportWrk(wrkDocker, []string{})
	threeNodes := append(slices.Clone(twoNodes), apigen.ReportedSwarmNode{ID: extSID, Hostname: "ext.example.org", Role: "worker", State: "ready", Availability: "active"})
	reportMgr(threeNodes, []string{})
	w = wanted()
	if w.List.Cleanup.KeepNetworks == nil || !*w.List.Cleanup.KeepNetworks {
		t.Errorf("expected keepNetworks=true with unmanaged swarm node, got %+v", w.List.Cleanup)
	}

	// 10. Wire JSON check: omitted containerNetworks decodes as nil, explicit [] decodes as non-nil [].
	var oldReport, newReport apigen.AgentContainerReport
	if err := json.Unmarshal([]byte(`{}`), &oldReport); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"containerNetworks":[]}`), &newReport); err != nil {
		t.Fatal(err)
	}
	if oldReport.ContainerNetworks != nil || newReport.ContainerNetworks == nil || len(newReport.ContainerNetworks) != 0 {
		t.Errorf("wire fidelity broken: old=%#v new=%#v", oldReport.ContainerNetworks, newReport.ContainerNetworks)
	}
}
