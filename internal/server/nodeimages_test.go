package server_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// What the clean-up of the registry reads of the images of the nodes (nodes-154). What is missing here is deleted there.

const ourRegistry = "registry.qits.example.org/"

var someDigest = "sha256:" + strings.Repeat("ab", 32)

type imageList struct {
	Images []struct {
		ID, Repository, Tag string
		Tags, Digests       []string
	}
	LookedAt, RemovedAt *time.Time
}

func imagesOn(t *testing.T, e *testkit.Env, node string) (out imageList) {
	t.Helper()
	e.Must(t, "qits:agent", "GET", nodesPath+"/"+node+"/images", nil, &out)
	if out.Images == nil {
		t.Error("images is null")
	}
	return out
}

// listing is a report of images. One without more is as an agent from before says it.
func listing(lookedAt any, images ...map[string]any) map[string]any {
	list := []any{}
	for i, more := range images {
		im := map[string]any{"id": fmt.Sprintf("sha256:%d", i), "repository": ourRegistry + "qits/app", "tag": "1", "digest": someDigest, "sizeBytes": 1, "createdAt": nil, "containers": 0}
		maps.Copy(im, more)
		list = append(list, im)
	}
	out := map[string]any{"images": list, "volumes": []any{}, "configs": []any{}, "secrets": []any{}}
	if lookedAt != nil {
		out["lookedAt"] = lookedAt
	}
	return out
}

// pinned are the pins with one of the reasons, as "image version node reason".
func pinned(t *testing.T, e *testkit.Env, reasons ...string) (out []string) {
	t.Helper()
	var got struct {
		Pins []struct {
			Image, Version string
			Targets        []struct{ Name, Reason string }
		}
	}
	e.Must(t, "qits:agent", "GET", "/nodes/api/pins/images", nil, &got)
	for _, p := range got.Pins {
		for _, target := range p.Targets {
			if slices.Contains(reasons, target.Reason) {
				out = append(out, p.Image+" "+p.Version+" "+target.Name+" "+target.Reason)
			}
		}
	}
	return out
}

func wantLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s\nwant %s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestTheImagesOfANodeHaveAllTheirNamesAndATime(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	if got := imagesOn(t, e, "alpha"); got.LookedAt != nil || len(got.Images) != 0 {
		t.Fatalf("no list yet: %+v", got)
	}
	first := e.Clock.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	alpha.managed = listing(first)
	alpha.report(t)
	if got := imagesOn(t, e, "alpha"); got.LookedAt == nil || !got.LookedAt.Equal(first) || len(got.Images) != 0 || got.RemovedAt != nil {
		t.Fatalf("no images: %+v", got)
	}

	tags := []string{ourRegistry + "qits/app:1", ourRegistry + "qits/app:2", ourRegistry + "qits/other:1"}
	digests := []string{ourRegistry + "qits/app@" + someDigest, ourRegistry + "qits/other@" + someDigest}
	alpha.managed = listing(first, map[string]any{"tags": tags, "digests": digests})
	alpha.report(t)
	if got := imagesOn(t, e, "alpha"); len(got.Images) != 1 || !slices.Equal(got.Images[0].Tags, tags) || !slices.Equal(got.Images[0].Digests, digests) || got.Images[0].Tag != "1" {
		t.Fatalf("%+v", got)
	}

	// The same images again, looked at later: only the time is new.
	hash := func() (out []byte) {
		if err := e.Pool.QueryRow(t.Context(), "SELECT report_hash FROM docker_agent").Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := hash()
	alpha.managed = listing(first.Add(time.Minute), map[string]any{"tags": tags, "digests": digests})
	alpha.report(t)
	if got := imagesOn(t, e, "alpha"); !got.LookedAt.Equal(first.Add(time.Minute)) || len(got.Images) != 1 {
		t.Errorf("%+v", got)
	}
	if !slices.Equal(before, hash()) {
		t.Error("a new time alone makes a new report")
	}

	// Its agent has started again and has not looked: the list of before stays, with its time.
	alpha.managed = nil
	alpha.report(t)
	alpha.report(t)
	if got := imagesOn(t, e, "alpha"); !got.LookedAt.Equal(first.Add(time.Minute)) || len(got.Images) != 1 {
		t.Errorf("after a start: %+v", got)
	}

	// A clock that is ahead makes no look younger than its report.
	alpha.managed = listing(e.Clock.Now().Add(time.Hour), map[string]any{})
	alpha.report(t)
	if got := imagesOn(t, e, "alpha"); got.LookedAt.After(e.Clock.Now()) {
		t.Errorf("looked at %s", got.LookedAt)
	}

	// An agent from before names one of each and no time.
	alpha.managed = listing(nil, map[string]any{}, map[string]any{"repository": "<none>", "tag": "<none>", "digest": nil})
	alpha.report(t)
	if got := imagesOn(t, e, "alpha"); len(got.Images) != 2 || len(got.Images[0].Tags)+len(got.Images[0].Digests) != 0 ||
		!slices.Equal(got.Images[1].Tags, tags[:1]) || !slices.Equal(got.Images[1].Digests, digests[:1]) {
		t.Errorf("an agent from before: %+v", got)
	}
}

// An agent from before nodes-154 repeats its list and gives no time. The clean-up of the registry takes no list that is older than 20 minutes.
func TestHowOldTheListOfAnAgentFromBeforeIs(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.managed = listing(nil, map[string]any{})
	alpha.report(t)
	at := func(what string, want time.Time) {
		t.Helper()
		if got := imagesOn(t, e, "alpha"); got.LookedAt == nil || !got.LookedAt.Equal(want) || len(got.Images) != 1 {
			t.Errorf("%s: %+v, want the time %s", what, got, want)
		}
	}
	others := 0
	hours := func(n int, cleanup bool) { // each report differs in something else
		for range n {
			e.Clock.Add(time.Hour)
			others++
			alpha.memory = map[string]any{"othersBytes": others * mebi}
			if cleanup {
				alpha.cleanup = cleaned(e.Clock.Now(), nil)
			}
			alpha.report(t)
		}
	}
	place := func() (at string) {
		if err := e.Pool.QueryRow(t.Context(), "SELECT ctid::text FROM node_managed").Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	written := place()
	hours(3, false)
	at("no clean-up", e.Clock.Now())
	hours(3, true)
	at("the same images for hours, and it looks", e.Clock.Now())
	e.Clock.Add(30 * time.Second)
	alpha.report(t)
	looked := e.Clock.Now().Add(-30 * time.Second)
	at("the same report again", looked)
	hours(3, false)
	at("its looks fail", looked)
	if place() != written {
		t.Error("a list that stays as it is was written again")
	}

	hours(1, true)
	last := e.Clock.Now()
	alpha.managed = nil
	hours(3, true)
	at("started again without a look at the images", last)
	alpha.managed = listing(nil, map[string]any{})
	hours(1, true)
	at("looked again", e.Clock.Now())
	last = e.Clock.Now()
	docker := alpha.docker
	alpha.docker = nil
	hours(2, true)
	at("Docker is silent", last)
	alpha.docker = docker
	hours(1, true)
	at("Docker answers again", e.Clock.Now())

	alpha.managed = nil
	last = e.Clock.Now()
	hours(2, true)
	e.Must(t, admin, "DELETE", nodesPath+"/alpha", nil, nil)
	at("removed", last)
}

func TestTheImagesOfARemovedNodeAreKeptForADay(t *testing.T) {
	start := func(t *testing.T) (*testkit.Env, *machine) {
		e := testkit.Start(t)
		e.Sync(t, "alpha")
		alpha := withDocker(t, e, 1, "alpha", 4000)
		alpha.managed = listing(e.Clock.Now(), map[string]any{"tags": []string{ourRegistry + "qits/app:1", ourRegistry + "qits/app:2", "not a name"}, "digests": []string{ourRegistry + "qits/app@" + someDigest}})
		alpha.report(t)
		wantLines(t, pinned(t, e, "REMOVED"))
		return e, alpha
	}
	kept := []string{"qits/app 1 alpha REMOVED", "qits/app 2 alpha REMOVED", "qits/app " + someDigest + " alpha REMOVED"}
	over := func(t *testing.T, e *testkit.Env) {
		t.Helper()
		e.Clock.Add(24*time.Hour - time.Minute)
		if err := e.Nodes.CleanUp(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantLines(t, pinned(t, e, "REMOVED"), kept...)
		e.Clock.Add(time.Minute)
		wantLines(t, pinned(t, e, "REMOVED"))
		if err := e.Nodes.CleanUp(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := count(t, e, "removed_node_images"); n != 0 {
			t.Errorf("%d lists stay", n)
		}
	}
	t.Run("removed", func(t *testing.T) {
		e, _ := start(t)
		e.Must(t, admin, "DELETE", nodesPath+"/alpha", nil, nil)
		wantLines(t, pinned(t, e, "REMOVED"), kept...)
		if got := imagesOn(t, e, "alpha"); len(got.Images) != 1 || got.RemovedAt == nil || !got.RemovedAt.Equal(e.Clock.Now()) || got.LookedAt == nil {
			t.Errorf("%+v", got)
		}
		over(t, e)
		if got := imagesOn(t, e, "alpha"); len(got.Images) != 0 || got.RemovedAt != nil || got.LookedAt != nil {
			t.Errorf("a day later: %+v", got)
		}
	})
	t.Run("deleted", func(t *testing.T) {
		e, _ := start(t)
		e.Delete(t, "alpha")
		wantLines(t, pinned(t, e, "REMOVED"), kept...)
		over(t, e)
	})
	t.Run("joined again", func(t *testing.T) {
		e, again := start(t)
		e.Join(t, "alpha", "second")
		again.name, again.managed = "second", nil // another machine, with keys of its own
		again.report(t)
		if got := imagesOn(t, e, "alpha"); got.LookedAt != nil || got.RemovedAt != nil || len(got.Images) != 0 {
			t.Errorf("the images of the machine of before are said to be those of the new one: %+v", got)
		}
		again.managed = listing(e.Clock.Now())
		again.report(t)
		wantLines(t, pinned(t, e, "REMOVED"), kept...)
		over(t, e)
	})
}

// The list of volumes stays too after a start of the agent, and then it is not known whether there are more (nodes-143).
func TestAListOfBeforeDoesNotSayThatNoVolumeIsLeft(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.managed = listing(e.Clock.Now())
	alpha.report(t)
	alpha.managed = nil
	alpha.report(t)
	e.Refused(t, 409, "has-leftovers", admin, "DELETE", entry("alpha"), nil)
	// The looks fail while Docker answers the rest: the agent repeats its last list.
	alpha.managed = listing(e.Clock.Now())
	alpha.report(t)
	e.Clock.Add(20 * time.Minute)
	alpha.report(t)
	e.Refused(t, 409, "has-leftovers", admin, "DELETE", entry("alpha"), nil)
	// Of a machine that is away the last list counts, however old.
	alpha.managed = listing(e.Clock.Now())
	alpha.report(t)
	e.Clock.Add(72 * time.Hour)
	e.Must(t, admin, "DELETE", entry("alpha"), nil, nil)
}

func TestThePinsHaveWhatAServiceGoesBackTo(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	named := func(tag string) map[string]any {
		return definition("d"+tag, map[string]any{"image": ourRegistry + "qits/app:" + tag})
	}
	alpha.becomes(t, id, "healthy", nil, named("1"))
	wantLines(t, pinned(t, e, "ROLLBACK"))
	alpha.becomes(t, id, "healthy", nil, named("2"))
	wantLines(t, pinned(t, e, "ROLLBACK", "PINNED"), "qits/app 1 alpha ROLLBACK", "qits/app 2 alpha PINNED")
	// While an update runs, both versions before it can be needed.
	putService(t, e, id, 200, named("3@"+someDigest))
	wantLines(t, pinned(t, e, "ROLLBACK", "PINNED"), "qits/app 1 alpha ROLLBACK", "qits/app 2 alpha ROLLBACK", "qits/app 3 alpha PINNED", "qits/app "+someDigest+" alpha PINNED")
	// After a rollback, Docker returns to the version that was left when it fails.
	if s := alpha.decides(t, id, 3, "healthy", nil); versionOf(s) == "" {
		t.Fatalf("%+v", s)
	}
	callService(t, e, "POST", "/"+id+"/rollback", 200, nil)
	left := []string{"qits/app 2 alpha PINNED", "qits/app 2 alpha ROLLBACK", "qits/app 3 alpha ROLLBACK", "qits/app " + someDigest + " alpha ROLLBACK"}
	wantLines(t, pinned(t, e, "ROLLBACK", "PINNED"), left...)
	alpha.decides(t, id, 4, "failed", map[string]any{"error": "it did not start"})
	wantLines(t, pinned(t, e, "ROLLBACK", "PINNED"), left...)
	// Another try leaves the same one: Docker still runs it.
	callService(t, e, "POST", "/"+id+"/rollback", 200, map[string]any{"deployment": "another try"})
	wantLines(t, pinned(t, e, "ROLLBACK", "PINNED"), left...)
	alpha.decides(t, id, 5, "failed", nil)
	wantLines(t, pinned(t, e, "ROLLBACK", "PINNED"), left...)
	putService(t, e, id, 200, named("5"))
	alpha.decides(t, id, 6, "healthy", nil)
	wantLines(t, pinned(t, e, "ROLLBACK", "PINNED"), "qits/app 2 alpha ROLLBACK", "qits/app 5 alpha PINNED")
	// So they are while no manager acts for the swarm.
	e.Exec(t, "UPDATE swarm SET acting_node = NULL")
	wantLines(t, pinned(t, e, "ROLLBACK", "PINNED"), "qits/app 2 nodes-control ROLLBACK", "qits/app 5 nodes-control PINNED")
}

func TestThePinsHaveTheAgentThatANodeIsToInstall(t *testing.T) {
	const next = "2026.1231.1"
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	e.Join(t, "alpha", "alpha")
	e.Report(t, testkit.ID(1), "alpha", 27812, nil)
	e.Store.Release(next)
	e.Must(t, "runner "+testkit.ID(1), "POST", nodesPath+"/"+testkit.ID(1)+"/agent-update",
		map[string]any{"platform": "linux-amd64", "installed": testkit.Build(testkit.AgentVersion), "platformHost": false, "failed": nil}, nil)
	wantLines(t, pinned(t, e, "PINNED"), "qits/nodes-control "+next+" alpha PINNED")
}
