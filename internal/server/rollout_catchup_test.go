package server_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func (m *machines) ownUpdateTo(name, version string) {
	m.t.Helper()
	m.says(m.own(name), "install", "")
	m.installed[name] = testkit.Build(version)
	m.reports(name, version)
	m.says(m.own(name), "current", "")
}

func (m *machines) rolloutNode(target string) rolloutNode {
	m.t.Helper()
	r := m.rollout()
	for _, n := range r.Nodes {
		if n.Node.Target == target {
			return n
		}
	}
	m.t.Fatalf("node %s not in rollout: %+v", target, r.Nodes)
	return rolloutNode{}
}

// Single-release ordering when all nodes share the same version: ordinary -> gateways -> platform host, by address.
func TestSingleReleaseOrderingUnchanged(t *testing.T) {
	m := ownFleet(t)
	m.Sync(t, "platform", "laptop", "nas", "gw")
	idOf["gw"] = 4
	defer delete(idOf, "gw")
	m.Join(t, "gw", "gw")
	m.installed["gw"] = testkit.Build(before)
	m.reports("gw", before)
	m.Gateway(t, "gw")
	m.says(m.own("gw"), "current", "")

	m.Store.Release(next)
	// All on the same version: ordinary (laptop, nas) -> gateway (gw) -> platform host (platform).
	m.says(m.own("platform"), "wait", "turn of laptop")
	m.says(m.own("gw"), "wait", "turn of laptop")
	m.says(m.own("nas"), "wait", "turn of laptop")
	m.ownUpdateTo("laptop", next)

	// laptop proved next; nas, gw, platform all still on before -> nas -> gw -> platform.
	m.says(m.own("platform"), "wait", "turn of nas")
	m.says(m.own("gw"), "wait", "turn of nas")
	m.ownUpdateTo("nas", next)

	m.says(m.own("platform"), "wait", "turn of gw")
	m.ownUpdateTo("gw", next)

	m.ownUpdateTo("platform", next)
	if r := m.rollout(); r.State != "current" {
		t.Fatalf("expected current rollout, got %s", r.states())
	}
}

// Rapid releases: once a lower-rank node proves the newest build, older-version nodes (including the
// platform host) update ahead of newer-version nodes, while the canary guard never gives an unproven
// build to a gateway or the platform host while an eligible lower-rank node is present.
func TestRapidReleasesCatchUpWithCanaryGuard(t *testing.T) {
	m := ownFleet(t)
	m.Sync(t, "platform", "laptop", "nas", "gw")
	idOf["gw"] = 4
	defer delete(idOf, "gw")
	m.Join(t, "gw", "gw")
	m.installed["gw"] = testkit.Build(before)
	m.reports("gw", before)
	m.Gateway(t, "gw")
	m.says(m.own("gw"), "current", "")

	// Release v1: only laptop updates before v2 arrives.
	const v1, v2 = "2026.1225.1", "2026.1225.2"
	m.Store.Release(v1)
	m.ownUpdateTo("laptop", v1)
	// nas, gw, platform are still on before (2026.1225.0).

	// Release v2 arrives quickly: laptop is on v1, nas/gw/platform are on before.
	m.Store.Release(v2)
	// Canary guard: neither gw nor platform can receive unproven v2 while ordinary nodes (nas, laptop) are eligible.
	m.says(m.own("platform"), "wait", "turn of nas")
	m.says(m.own("gw"), "wait", "turn of nas")
	// Between ordinary nodes, nas (before) is older than laptop (v1), so nas goes first.
	m.says(m.own("laptop"), "wait", "turn of nas")
	m.ownUpdateTo("nas", v2)

	// Now nas (ordinary) proved v2! Canary guard is satisfied for both gw and platform.
	// Remaining behind nodes: gw (before, rank 1), platform (before, rank 2), laptop (v1, rank 0).
	// Older version (before) beats newer version (v1): gw -> platform -> laptop!
	m.says(m.own("laptop"), "wait", "turn of gw")
	m.says(m.own("platform"), "wait", "turn of gw")
	m.ownUpdateTo("gw", v2)

	// platform (before) STILL beats laptop (v1)!
	m.says(m.own("laptop"), "wait", "turn of platform")
	m.ownUpdateTo("platform", v2)

	// Finally laptop (v1) updates to v2.
	m.ownUpdateTo("laptop", v2)
	if r := m.rollout(); r.State != "current" {
		t.Fatalf("expected current rollout, got %s", r.states())
	}
}

// Canary guard when all ordinary nodes are offline: gateway can prove the build, and only after
// gateway is current can the platform host receive it.
func TestCanaryGuardWhenNoOrdinaryNodeAsks(t *testing.T) {
	m := ownFleet(t)
	m.Gateway(t, "nas") // make nas a gateway, laptop is the only ordinary node
	m.Store.Release(next)

	// Advance 16 minutes so laptop stops asking (offline). nas (gateway) and platform stay online.
	m.Clock.Add(16 * time.Minute)
	m.reports("nas", before)
	m.reports("platform", before)
	m.says(m.own("nas"), "install", "") // no eligible ordinary node -> gateway proceeds as canary
	// Platform host still waits for nas (non-platform-host canary).
	m.says(m.own("platform"), "wait", "nas was told")
	m.installed["nas"] = testkit.Build(next)
	m.reports("nas", next)
	m.says(m.own("nas"), "current", "")

	// Now gw is current -> platform host can update.
	m.ownUpdateTo("platform", next)
}

// A node holding the offer that reports waiting for release steps yields to another eligible node,
// records deferred_at, clears waiting, and receives the offer again once the other node finishes.
func TestWaitingNodeYieldsWhenAnotherEligibleNodeExists(t *testing.T) {
	m := ownFleet(t)
	m.Store.Release(next)
	m.says(m.own("laptop"), "install", "")

	since := m.Clock.Now().UTC().Truncate(time.Second)
	m.waiting["laptop"] = map[string]any{"reason": "a step runs in rel-1", "since": since}
	m.Clock.Add(5 * time.Minute)
	// nas is asking and behind -> laptop yields to nas!
	m.says(m.own("laptop"), "wait", "yielding to nas while waiting for release steps")
	if n := m.rolloutNode("laptop"); n.State != "waiting" || n.Waiting != nil {
		t.Fatalf("expected laptop waiting with nil Waiting after yield, got %+v", n)
	}

	// laptop polling again while deferred still lets nas go first.
	delete(m.waiting, "laptop")
	m.says(m.own("laptop"), "wait", "turn of nas")

	// nas takes the offer and completes!
	m.ownUpdateTo("nas", next)

	// Now nas is current -> platform (non-deferred) is ahead of laptop (deferred for 15 min).
	m.says(m.own("laptop"), "wait", "turn of platform")
	m.ownUpdateTo("platform", next)

	// All others are current -> laptop immediately gets the offer again (even within 15 min) and deferred_at is cleared.
	m.ownUpdateTo("laptop", next)
	if r := m.rollout(); r.State != "current" {
		t.Fatalf("expected current rollout, got %s", r.states())
	}
}

// A node waiting for release steps keeps its offer when it is the ONLY eligible canary (gateway and
// platform host are blocked by the canary guard), or when all other behind nodes are also deferred.
func TestWaitingNodeKeepsOfferWhenNoOtherEligibleNode(t *testing.T) {
	m := ownFleet(t)
	// Make nas a gateway so laptop is the ONLY ordinary node.
	m.Gateway(t, "nas")
	m.Store.Release(next)
	m.says(m.own("laptop"), "install", "")

	since := m.Clock.Now().UTC().Truncate(time.Second)
	m.waiting["laptop"] = map[string]any{"reason": "a step runs in rel-1", "since": since}
	m.Clock.Add(5 * time.Minute)
	// nas (gateway) and platform are both blocked by canary guard -> laptop MUST keep its offer!
	m.says(m.own("laptop"), "install", "")
	if n := m.rolloutNode("laptop"); n.State != "installing" || n.Waiting == nil || n.Waiting.Reason != "a step runs in rel-1" {
		t.Fatalf("expected laptop to keep offer and waiting, got %+v", n)
	}

	// Even if nas and platform keep asking, laptop keeps its offer.
	m.says(m.own("nas"), "wait", "laptop was told")
	m.says(m.own("platform"), "wait", "laptop was told")
	// A poll from laptop's runner (other != "") must NOT clear laptop's waiting state.
	m.wants("laptop", "wait", "updates itself")
	if n := m.rolloutNode("laptop"); n.Waiting == nil || n.Waiting.Reason != "a step runs in rel-1" {
		t.Fatalf("runner poll cleared updater waiting state: %+v", n)
	}
	m.Clock.Add(5 * time.Minute)
	m.says(m.own("laptop"), "install", "")

	// Also verify two ordinary nodes both running release steps do not ping-pong:
	// First node yields, second takes offer and reports waiting -> first is deferred, so second keeps offer!
	m2 := ownFleet(t)
	m2.Store.Release(next)
	m2.says(m2.own("laptop"), "install", "")
	s2 := m2.Clock.Now().UTC().Truncate(time.Second)
	m2.waiting["laptop"] = map[string]any{"reason": "step A", "since": s2}
	m2.says(m2.own("laptop"), "wait", "yielding to nas")

	m2.says(m2.own("nas"), "install", "")
	m2.waiting["nas"] = map[string]any{"reason": "step B", "since": s2}
	// laptop is deferred and platform is blocked by canary guard -> nas keeps its offer!
	m2.says(m2.own("nas"), "install", "")
	if n := m2.rolloutNode("nas"); n.State != "installing" || n.Waiting == nil || n.Waiting.Reason != "step B" {
		t.Fatalf("expected nas to keep offer when laptop is deferred, got %+v", n)
	}
}

// behindSince is recorded on the first behind ask, persists across subsequent releases, and clears on
// current, later (rollback), and rejoin.
func TestBehindSincePersistsAcrossReleasesAndClears(t *testing.T) {
	m := ownFleet(t)
	// Initially all current -> behindSince is nil.
	for _, name := range []string{"laptop", "nas", "platform"} {
		if n := m.rolloutNode(name); n.BehindSince != nil {
			t.Fatalf("expected nil behindSince initially for %s, got %v", name, n.BehindSince)
		}
	}

	const v1, v2 = "2026.1225.1", "2026.1225.2"
	m.Store.Release(v1)
	t1 := m.Clock.Now().UTC()
	m.says(m.own("platform"), "wait", "turn of laptop")
	if n := m.rolloutNode("platform"); n.BehindSince == nil || !n.BehindSince.Equal(t1) {
		t.Fatalf("expected platform behindSince=%v, got %v", t1, n.BehindSince)
	}

	// laptop updates to v1; its behindSince is set while behind and cleared once current.
	m.Clock.Add(2 * time.Minute)
	m.says(m.own("laptop"), "install", "")
	if n := m.rolloutNode("laptop"); n.BehindSince == nil {
		t.Fatal("expected laptop behindSince non-nil while installing")
	}
	m.installed["laptop"] = testkit.Build(v1)
	m.reports("laptop", v1)
	m.says(m.own("laptop"), "current", "")
	if n := m.rolloutNode("laptop"); n.BehindSince != nil {
		t.Fatalf("expected laptop behindSince cleared on current, got %v", n.BehindSince)
	}

	// Release v2 arrives 10 minutes later: platform asks again and its behindSince MUST stay t1!
	m.Clock.Add(10 * time.Minute)
	m.Store.Release(v2)
	m.says(m.own("platform"), "wait", "turn of nas")
	if n := m.rolloutNode("platform"); n.BehindSince == nil || !n.BehindSince.Equal(t1) {
		t.Fatalf("expected platform behindSince to persist at %v across v2, got %v", t1, n.BehindSince)
	}

	// nas asks while behind, then rejoins -> behindSince is cleared on rejoin.
	m.says(m.own("nas"), "install", "")
	if n := m.rolloutNode("nas"); n.BehindSince == nil {
		t.Fatal("expected nas behindSince non-nil")
	}
	m.Join(t, "nas", "nas")
	if n := m.rolloutNode("nas"); n.BehindSince != nil {
		t.Fatalf("expected nas behindSince cleared on rejoin, got %v", n.BehindSince)
	}

	// Rollback: service goes back to before (2026.1225.0). laptop is on v1 (later) -> behindSince stays nil.
	// platform is on before -> becomes current -> behindSince cleared!
	m.Store.Release(before)
	m.says(m.own("platform"), "current", "")
	if n := m.rolloutNode("platform"); n.BehindSince != nil {
		t.Fatalf("expected platform behindSince cleared after rollback to its version, got %v", n.BehindSince)
	}
}
