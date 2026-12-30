package server_test

import (
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestKeepOnPullFailureControlPlane(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 1000)
	alpha.abilities = []string{"keep-on-pull-failure"}
	alpha.report(t)

	// keepOnPullFailure: false is normalized to nil (same request as omitted, and omitted from WantedSpec).
	put(t, e, cid(1), request(400, map[string]any{"keepOnPullFailure": false}))
	if c := put(t, e, cid(1), request(400, nil)); c.Generation != 1 {
		t.Fatalf("omitted after false bumped generation to %d", c.Generation)
	}
	var rawWanted struct {
		Containers []struct{ Spec map[string]any }
	}
	e.Must(t, "", "GET", wantedPath, nil, &rawWanted, alpha.headers(t)...)
	if _, has := rawWanted.Containers[0].Spec["keepOnPullFailure"]; has {
		t.Errorf("expected keepOnPullFailure omitted from WantedSpec when false: %+v", rawWanted.Containers[0].Spec)
	}

	// Gen 1 running with 400 MiB (600 MiB free on alpha).
	alpha.containers = []any{reported(cid(1), 1, "running", map[string]any{"limitMb": 400, "limitChange": 1})}
	alpha.report(t)

	// Gen 2 requests keepOnPullFailure: true with a new image and lower memory (300 MiB).
	req2 := request(300, map[string]any{"image": "app:2", "keepOnPullFailure": true})
	if c := put(t, e, cid(1), req2); c.Generation != 2 {
		t.Fatalf("expected generation 2, got %d", c.Generation)
	}
	if list := alpha.take(t); !list.Containers[0].Spec.KeepOnPullFailure {
		t.Fatalf("expected keepOnPullFailure=true in WantedSpec: %+v", list.Containers[0].Spec)
	}

	// During pulling, memory stays reserved (400 MiB held > 300 MiB wanted -> 600 MiB free).
	alpha.containers = []any{reported(cid(1), 2, "pulling", map[string]any{"limitMb": 400, "limitChange": 1})}
	alpha.report(t)
	e.Refused(t, 409, "no-space", testkit.Admin, "PUT", containersPath+"/"+cid(2), request(650, nil))

	// Pull fails: agent reports gen 2 running with pullFailed=true, problem, and limitMb=400.
	alpha.containers = []any{reported(cid(1), 2, "running", map[string]any{
		"pullFailed":  true,
		"problem":     "the image app:2 could not be pulled: manifest unknown",
		"limitMb":     400,
		"limitChange": 1,
	})}
	alpha.report(t)

	var view struct {
		Generation  int64
		State       string
		PullFailed  *bool
		Problem     *string
		MemoryWaits any
	}
	e.Must(t, testkit.Admin, "GET", containersPath+"/"+cid(1), nil, &view)
	if view.Generation != 2 || view.State != "running" || view.PullFailed == nil || !*view.PullFailed {
		t.Fatalf("unexpected container view: %+v", view)
	}
	if view.Problem == nil || *view.Problem != "the image app:2 could not be pulled: manifest unknown" {
		t.Fatalf("unexpected problem: %+v", view.Problem)
	}
	if view.MemoryWaits != nil {
		t.Fatalf("memoryWaits must be nil when pullFailed=true, got %+v", view.MemoryWaits)
	}

	// Memory is still reserved (counted = max(300, 400) = 400 MiB -> 600 MiB free, so 650 MiB refused).
	e.Refused(t, 409, "no-space", testkit.Admin, "PUT", containersPath+"/"+cid(2), request(650, nil))

	// Retrying the exact same PUT when pullFailed=true bumps generation to 3.
	if c := put(t, e, cid(1), req2); c.Generation != 3 {
		t.Fatalf("retry PUT on pullFailed did not bump generation: got %d", c.Generation)
	}
	// An immediate duplicate PUT before the agent reports gen 3 stays at generation 3.
	if c := put(t, e, cid(1), req2); c.Generation != 3 {
		t.Fatalf("duplicate PUT before gen 3 report bumped generation to %d", c.Generation)
	}

	// Agent reports gen 3 pullFailed too; POST /start also bumps generation to 4.
	alpha.containers = []any{reported(cid(1), 3, "running", map[string]any{
		"pullFailed": true,
		"problem":    "the image app:2 could not be pulled: still failing",
		"limitMb":    400,
	})}
	alpha.report(t)
	var started container
	e.Must(t, testkit.Admin, "POST", containersPath+"/"+cid(1)+"/start", nil, &started)
	if started.Generation != 4 {
		t.Fatalf("POST /start on pullFailed did not bump generation: got %d", started.Generation)
	}

	// If the old container exits, agent reports state=failed (pullFailed omitted) -> memory is freed.
	alpha.containers = []any{reported(cid(1), 4, "failed", map[string]any{
		"problem": "the image app:2 could not be pulled: still failing",
	})}
	alpha.report(t)
	var failedView struct {
		Generation int64
		State      string
		PullFailed *bool
	}
	e.Must(t, testkit.Admin, "GET", containersPath+"/"+cid(1), nil, &failedView)
	if failedView.State != "failed" || failedView.PullFailed != nil {
		t.Fatalf("expected state=failed without pullFailed, got %+v", failedView)
	}
	// All 1000 MiB is free now, so 650 MiB succeeds.
	put(t, e, cid(2), request(650, nil))
}
