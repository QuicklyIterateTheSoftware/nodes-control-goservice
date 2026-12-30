package managed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

type fakeHost struct {
	mu      sync.Mutex
	now     time.Time
	changes int
}

func (h *fakeHost) Log() *slog.Logger { return slog.New(slog.DiscardHandler) }
func (h *fakeHost) Now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.now.IsZero() {
		return time.Now()
	}
	return h.now
}
func (h *fakeHost) Changed() {
	h.mu.Lock()
	h.changes++
	h.mu.Unlock()
}

func countCalls(calls []string, target string) int {
	n := 0
	for _, c := range calls {
		if c == target {
			n++
		}
	}
	return n
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestManagedInventoryPlatformOnlyAndNoSecretValues(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	d := enginetest.New(t)
	d.SetSwarm("manager")
	cli := engine.New(d.Socket)

	// Load platform images, mirrored third-party image used by platform container, and foreign image.
	d.Load("registry.qits.example.org/qits/app:1.0", enginetest.Image{})
	d.Load("registry.qits.example.org/hub/postgres:16", enginetest.Image{})
	d.Load("registry.qits.example.org/qits/unused-platform:2.0", enginetest.Image{})
	d.Load("docker.io/library/foreign-tool:latest", enginetest.Image{})

	// Create platform volumes and foreign volume.
	if _, err := cli.CreateVolume(ctx, "nodes-c1-data", map[string]string{"qits.nodes.id": "v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.CreateVolume(ctx, "shared-cache", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.CreateVolume(ctx, "qits-system-runner-mirror-git-abcd1234", map[string]string{"qits.nodes.mirror.data": "mirror"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.CreateVolume(ctx, "foreign-vol", map[string]string{"other": "true"}); err != nil {
		t.Fatal(err)
	}

	// Create a managed container (using mirrored postgres image + platform volume + shared volume).
	cid, _, err := cli.Create(ctx, engine.Spec{
		Name:   "nodes-c1",
		Image:  "registry.qits.example.org/hub/postgres:16",
		Labels: map[string]string{"qits.nodes.id": "00000000-0000-4000-8000-000000000001"},
		Mounts: []engine.Mount{
			{Volume: "nodes-c1-data", Target: "/data"},
			{Volume: "shared-cache", Target: "/cache"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Start(ctx, cid); err != nil {
		t.Fatal(err)
	}

	// Create a foreign container (using foreign image + foreign volume).
	fid, _, err := cli.Create(ctx, engine.Spec{
		Name:   "foreign-box",
		Image:  "docker.io/library/foreign-tool:latest",
		Labels: map[string]string{"user": "stranger"},
		Mounts: []engine.Mount{{Volume: "foreign-vol", Target: "/work"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Start(ctx, fid); err != nil {
		t.Fatal(err)
	}

	// Create an ephemeral glances terminal container (must be excluded from platform containers).
	if _, _, err := cli.Create(ctx, engine.Spec{
		Name:   "nodes-terminal-glances-12345678",
		Image:  "docker.io/library/foreign-tool:latest",
		Labels: map[string]string{"qits.nodes.terminal": "12345678-0000-4000-8000-000000000001"},
	}); err != nil {
		t.Fatal(err)
	}

	// Create platform & foreign Swarm configs and secrets.
	d.AddConfig("platform-cfg", map[string]string{"qits.nodes.id": "svc-1"}, []byte("TOP-SECRET-CONFIG-DATA"))
	d.AddConfig("foreign-cfg", map[string]string{"other": "1"}, []byte("FOREIGN-CONFIG-DATA"))
	d.AddSecret("platform-db-pass", map[string]string{"qits.nodes.id": "svc-1"}, []byte("SUPER-SECRET-PASSWORD-VALUE"))
	d.AddSecret("foreign-secret", map[string]string{"other": "1"}, []byte("FOREIGN-SECRET-VALUE"))

	host := &fakeHost{now: time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)}
	loop := newLoop(host, Options{Docker: cli, Tick: 10 * time.Millisecond})
	loop.Take(&control.WantedList{
		Version: 1,
		Containers: []control.WantedContainer{{
			ID: "00000000-0000-4000-8000-000000000001",
			Spec: control.ContainerSpec{
				SharedVolumes: []control.Mount{{ID: "sv1", Name: "shared-cache", DockerName: "shared-cache", Path: "/cache"}},
			},
		}},
		Cleanup: &control.WantedCleanup{
			ImagePrefixes:  []string{"registry.qits.example.org/qits/"},
			RegistryPrefix: "registry.qits.example.org/",
		},
	})
	loop.look(ctx)

	var report control.ContainersReport
	loop.Add(&report)
	if report.Managed == nil {
		t.Fatal("expected Managed to be populated")
	}

	// Verify images: includes postgres (used by platform container), app & unused-platform (ImagePrefixes), EXCLUDES foreign-tool!
	var imgRepos []string
	for _, im := range report.Managed.Images {
		imgRepos = append(imgRepos, im.Repository)
		if strings.Contains(im.Repository, "foreign") {
			t.Errorf("foreign image leaked: %+v", im)
		}
		if strings.HasSuffix(im.Repository, "hub/postgres") && im.Containers != 1 {
			t.Errorf("postgres image containers = %d, want 1", im.Containers)
		}
	}
	for _, want := range []string{"registry.qits.example.org/hub/postgres", "registry.qits.example.org/qits/app", "registry.qits.example.org/qits/unused-platform"} {
		if !slices.Contains(imgRepos, want) {
			t.Errorf("missing expected platform image %s in %v", want, imgRepos)
		}
	}

	// Verify volumes: includes nodes-c1-data, shared-cache, mirror volume; EXCLUDES foreign-vol!
	volByName := map[string]control.ManagedVolume{}
	for _, v := range report.Managed.Volumes {
		volByName[v.Name] = v
		if v.Name == "foreign-vol" {
			t.Errorf("foreign volume leaked: %+v", v)
		}
	}
	if v, ok := volByName["nodes-c1-data"]; !ok || v.Unused || v.Kind != control.ManagedVolumeContainer {
		t.Errorf("nodes-c1-data = %+v", v)
	}
	if v, ok := volByName["shared-cache"]; !ok || v.Unused || v.Kind != control.ManagedVolumeShared {
		t.Errorf("shared-cache = %+v", v)
	}
	if v, ok := volByName["qits-system-runner-mirror-git-abcd1234"]; !ok || !v.Unused || v.Kind != control.ManagedVolumeMirror {
		t.Errorf("mirror volume = %+v", v)
	}

	// Verify configs: ONLY platform-cfg, NO foreign-cfg, NO config data!
	if len(report.Managed.Configs) != 1 || report.Managed.Configs[0].Name != "platform-cfg" {
		t.Fatalf("configs = %+v, want only platform-cfg", report.Managed.Configs)
	}

	// Verify secrets: ONLY platform-db-pass, NO foreign-secret, strictly ONLY {"name": "..."}, NO values!
	if len(report.Managed.Secrets) != 1 || report.Managed.Secrets[0].Name != "platform-db-pass" {
		t.Fatalf("secrets = %+v, want only platform-db-pass", report.Managed.Secrets)
	}
	raw, err := json.Marshal(report.Managed)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"SUPER-SECRET-PASSWORD-VALUE", "FOREIGN-SECRET-VALUE", "TOP-SECRET-CONFIG-DATA", "FOREIGN-CONFIG-DATA", "foreign-vol", "foreign-tool", "foreign-cfg", "foreign-secret"} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("report JSON contains forbidden string %q: %s", forbidden, string(raw))
		}
	}
}

func TestFollowIgnoresExecAndHealthEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	d := enginetest.New(t)
	d.SetSwarm("manager")
	cli := engine.New(d.Socket)
	d.Load("registry.qits.example.org/qits/app:1.0", enginetest.Image{HealthCheck: true})

	containerIDs := make([]string, 0, 10)
	for i := range 10 {
		cid, _, err := cli.Create(ctx, engine.Spec{
			Name:   fmt.Sprintf("nodes-hc-%d", i),
			Image:  "registry.qits.example.org/qits/app:1.0",
			Labels: map[string]string{"qits.nodes.id": fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cli.Start(ctx, cid); err != nil {
			t.Fatal(err)
		}
		containerIDs = append(containerIDs, cid)
	}

	pause := 50 * time.Millisecond
	host := &fakeHost{}
	loop := newLoop(host, Options{Docker: cli, Tick: 10 * time.Millisecond, Pause: pause})
	loop.Take(&control.WantedList{Version: 1})
	loopCtx, stopLoop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- loop.Run(loopCtx) }()
	t.Cleanup(func() {
		stopLoop()
		<-done
	})

	d.WaitListening(1)
	waitUntil(t, 2*time.Second, "initial look", func() bool {
		return countCalls(d.Calls(), "GET /containers/json") >= 1
	})
	// The start replays the events of the last 5 s, and its looks take as long as the machine
	// is busy: go on when there was none for ten pauses in a row.
	looks, quietSince := -1, time.Now()
	waitUntil(t, 8*time.Second, "the looks of the start to end", func() bool {
		calls := d.Calls()
		n := countCalls(calls, "GET /containers/json") + countCalls(calls, "GET /images/json") + countCalls(calls, "GET /volumes")
		if n != looks {
			looks, quietSince = n, time.Now()
		}
		return time.Since(quietSince) >= 10*pause
	})

	// Open a control watcher subscribed specifically to exec/health events to prove
	// enginetest genuinely emits and filters Actions on the wire.
	controlStream, err := cli.Events(ctx, engine.EventFilter{
		Types:   []string{"container"},
		Actions: []string{"exec_create", "exec_start", "exec_die", "health_status"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer controlStream.Close()
	d.WaitListening(2)

	before := d.Calls()
	baseContainers := countCalls(before, "GET /containers/json")
	baseImages := countCalls(before, "GET /images/json")
	baseVolumes := countCalls(before, "GET /volumes")

	// Fire 30 healthcheck exec events (3 per container) + health_status + non-lifecycle events.
	for i, cid := range containerIDs {
		attrs := map[string]string{"name": fmt.Sprintf("nodes-hc-%d", i)}
		d.EmitEvent("container", "exec_create: /bin/sh -c curl -f http://localhost/health", cid, attrs)
		d.EmitEvent("container", "exec_start: /bin/sh -c curl -f http://localhost/health", cid, attrs)
		d.EmitEvent("container", "exec_die", cid, attrs)
		d.EmitEvent("container", "exec_detach", cid, attrs)
		d.EmitEvent("container", "attach", cid, attrs)
		d.EmitEvent("container", "resize", cid, attrs)
		d.EmitEvent("container", "top", cid, attrs)
		d.SetHealth(cid, "healthy")
	}

	// Confirm the control watcher received all 40 exec/health events (30 exec + 10 health_status).
	for n := range 40 {
		ev, err := controlStream.Next()
		if err != nil {
			t.Fatalf("control watcher failed after %d events: %v", n, err)
		}
		if ev.Type != "container" {
			t.Fatalf("unexpected event type %q", ev.Type)
		}
	}

	// Wait well beyond Pause; managed loop must have performed ZERO extra looks.
	time.Sleep(4 * pause)
	after := d.Calls()
	if got := countCalls(after, "GET /containers/json") - baseContainers; got != 0 {
		t.Errorf("extra GET /containers/json calls = %d, want 0", got)
	}
	if got := countCalls(after, "GET /images/json") - baseImages; got != 0 {
		t.Errorf("extra GET /images/json calls = %d, want 0", got)
	}
	if got := countCalls(after, "GET /volumes") - baseVolumes; got != 0 {
		t.Errorf("extra GET /volumes calls = %d, want 0", got)
	}
}

func TestFollowDebouncesLifecycleBurst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	d := enginetest.New(t)
	d.SetSwarm("manager")
	cli := engine.New(d.Socket)
	d.Load("registry.qits.example.org/qits/app:1.0", enginetest.Image{})

	pause := 180 * time.Millisecond
	host := &fakeHost{}
	loop := newLoop(host, Options{Docker: cli, Tick: 10 * time.Millisecond, Pause: pause})
	loop.Take(&control.WantedList{
		Version: 1,
		Cleanup: &control.WantedCleanup{
			ImagePrefixes:  []string{"registry.qits.example.org/qits/"},
			RegistryPrefix: "registry.qits.example.org/",
		},
	})
	loopCtx, stopLoop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- loop.Run(loopCtx) }()
	t.Cleanup(func() {
		stopLoop()
		<-done
	})

	d.WaitListening(1)
	waitUntil(t, 2*time.Second, "initial look", func() bool {
		return countCalls(d.Calls(), "GET /containers/json") >= 1
	})
	// Wait past Pause so the loop is idle (quiet period before burst).
	time.Sleep(pause + 60*time.Millisecond)

	before := d.Calls()
	baseContainers := countCalls(before, "GET /containers/json")
	baseImages := countCalls(before, "GET /images/json")
	baseVolumes := countCalls(before, "GET /volumes")

	// Emit a burst of 20+ relevant lifecycle events mixed with exec_* and health_status events.
	if _, err := cli.CreateVolume(ctx, "nodes-transient-vol", map[string]string{"qits.nodes.id": "tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := cli.RemoveVolume(ctx, "nodes-transient-vol"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.CreateVolume(ctx, "nodes-final-vol", map[string]string{"qits.nodes.id": "final"}); err != nil {
		t.Fatal(err)
	}
	cid, _, err := cli.Create(ctx, engine.Spec{
		Name:   "nodes-final-ctr",
		Image:  "registry.qits.example.org/qits/app:1.0",
		Labels: map[string]string{"qits.nodes.id": "00000000-0000-4000-8000-000000000099"},
		Mounts: []engine.Mount{{Volume: "nodes-final-vol", Target: "/data"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Start(ctx, cid); err != nil {
		t.Fatal(err)
	}
	for i := range 16 {
		d.EmitEvent("container", "exec_create: /bin/sh -c true", cid, map[string]string{"name": "nodes-final-ctr"})
		d.EmitEvent("container", "exec_start: /bin/sh -c true", cid, map[string]string{"name": "nodes-final-ctr"})
		d.EmitEvent("container", "exec_die", cid, map[string]string{"name": "nodes-final-ctr"})
		d.EmitEvent("container", "health_status: healthy", cid, map[string]string{"name": "nodes-final-ctr"})
		switch i % 4 {
		case 0:
			d.EmitEvent("image", "pull", "registry.qits.example.org/qits/app:1.0", nil)
		case 1:
			d.EmitEvent("container", "create", cid, map[string]string{"name": "nodes-final-ctr"})
		case 2:
			d.EmitEvent("container", "start", cid, map[string]string{"name": "nodes-final-ctr"})
		case 3:
			d.EmitEvent("volume", "destroy", "nodes-transient-vol", nil)
		}
	}

	hasVol := func(name string) (control.ManagedVolume, bool) {
		var r control.ContainersReport
		loop.Add(&r)
		if r.Managed == nil {
			return control.ManagedVolume{}, false
		}
		for _, v := range r.Managed.Volumes {
			if v.Name == name {
				return v, true
			}
		}
		return control.ManagedVolume{}, false
	}

	waitUntil(t, 2*time.Second, "final state reflected after burst", func() bool {
		v, ok := hasVol("nodes-final-vol")
		return ok && !v.Unused && slices.Contains(v.UsedBy, "nodes-final-ctr")
	})
	// Wait past another Pause to confirm no stray second look occurs.
	time.Sleep(pause + 60*time.Millisecond)

	afterBurst1 := d.Calls()
	if got := countCalls(afterBurst1, "GET /containers/json") - baseContainers; got != 1 {
		t.Errorf("burst 1 GET /containers/json calls = %d, want 1", got)
	}
	if got := countCalls(afterBurst1, "GET /images/json") - baseImages; got != 1 {
		t.Errorf("burst 1 GET /images/json calls = %d, want 1", got)
	}
	if got := countCalls(afterBurst1, "GET /volumes") - baseVolumes; got != 1 {
		t.Errorf("burst 1 GET /volumes calls = %d, want 1", got)
	}
	if _, ok := hasVol("nodes-transient-vol"); ok {
		t.Error("destroyed transient volume still present in report")
	}

	// Second check: events arriving inside the Pause window after a look coalesce into one
	// single look that waits until Pause has elapsed.
	// Trigger one look and immediately emit a second burst inside the pause window.
	if _, err := cli.CreateVolume(ctx, "nodes-second-vol", map[string]string{"qits.nodes.id": "second"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "second volume reflected", func() bool {
		_, ok := hasVol("nodes-second-vol")
		return ok
	})
	mid := d.Calls()
	midContainers := countCalls(mid, "GET /containers/json")

	// Immediately inside the pause window after that look, create a third volume + 10 events.
	if _, err := cli.CreateVolume(ctx, "nodes-third-vol", map[string]string{"qits.nodes.id": "third"}); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		d.EmitEvent("service", "update", "svc-1", map[string]string{"name": "svc-1"})
	}
	// Still well inside Pause: no look should have fired yet.
	time.Sleep(pause / 3)
	if got := countCalls(d.Calls(), "GET /containers/json") - midContainers; got != 0 {
		t.Errorf("look fired too early inside Pause window: got %d extra calls, want 0", got)
	}
	waitUntil(t, 2*time.Second, "third volume reflected after pause", func() bool {
		_, ok := hasVol("nodes-third-vol")
		return ok
	})
	time.Sleep(pause + 60*time.Millisecond)
	if got := countCalls(d.Calls(), "GET /containers/json") - midContainers; got != 1 {
		t.Errorf("in-window burst GET /containers/json calls = %d, want 1", got)
	}
}

func TestTakeBurstCoalescesAndReflectsFinalState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	d := enginetest.New(t)
	cli := engine.New(d.Socket)
	d.Load("registry.qits.example.org/p1/a:1.0", enginetest.Image{})
	d.Load("registry.qits.example.org/p2/b:1.0", enginetest.Image{})

	pause := 150 * time.Millisecond
	host := &fakeHost{}
	loop := newLoop(host, Options{Docker: cli, Tick: 10 * time.Millisecond, Pause: pause})
	loop.Take(&control.WantedList{Version: 1})
	loopCtx, stopLoop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- loop.Run(loopCtx) }()
	t.Cleanup(func() {
		stopLoop()
		<-done
	})

	d.WaitListening(1)
	waitUntil(t, 2*time.Second, "initial look", func() bool {
		return countCalls(d.Calls(), "GET /containers/json") >= 1
	})
	time.Sleep(pause + 50*time.Millisecond)

	base := countCalls(d.Calls(), "GET /containers/json")
	for i := range 15 {
		prefix := "registry.qits.example.org/p1/"
		if i == 14 {
			prefix = "registry.qits.example.org/p2/"
		}
		loop.Take(&control.WantedList{
			Version: 1,
			Cleanup: &control.WantedCleanup{ImagePrefixes: []string{prefix}},
		})
	}

	waitUntil(t, 2*time.Second, "final Take prefix reflected", func() bool {
		var r control.ContainersReport
		loop.Add(&r)
		if r.Managed == nil || len(r.Managed.Images) != 1 {
			return false
		}
		return r.Managed.Images[0].Repository == "registry.qits.example.org/p2/b"
	})
	time.Sleep(pause + 50*time.Millisecond)
	if got := countCalls(d.Calls(), "GET /containers/json") - base; got != 1 {
		t.Errorf("Take burst GET /containers/json calls = %d, want 1", got)
	}
}

// The loops start before the saved wanted list is loaded. A look before that would miss the images that no container has.
func TestTheFirstLookWaitsForTheWantedList(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	d := enginetest.New(t)
	cli := engine.New(d.Socket)
	d.Load("registry.qits.example.org/qits/previous:1.0", enginetest.Image{})

	loop := newLoop(&fakeHost{}, Options{Docker: cli, Tick: 10 * time.Millisecond, Pause: 50 * time.Millisecond})
	loopCtx, stopLoop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- loop.Run(loopCtx) }()
	t.Cleanup(func() {
		stopLoop()
		<-done
	})
	managed := func() *control.ReportedManaged {
		var r control.ContainersReport
		loop.Add(&r)
		return r.Managed
	}

	d.WaitListening(1)
	d.EmitEvent("image", "pull", "registry.qits.example.org/qits/previous:1.0", nil)
	time.Sleep(200 * time.Millisecond)
	if n := countCalls(d.Calls(), "GET /images/json"); n != 0 || managed() != nil {
		t.Fatalf("looked %d times without a wanted list, and reports %+v", n, managed())
	}

	loop.Take(&control.WantedList{Version: 1, Cleanup: &control.WantedCleanup{ImagePrefixes: []string{"registry.qits.example.org/qits/"}}})
	waitUntil(t, 2*time.Second, "the first look", func() bool { return managed() != nil })
	if got := managed().Images; len(got) != 1 || got[0].Repository != "registry.qits.example.org/qits/previous" {
		t.Errorf("the first look has %+v", got)
	}
}

func TestAnImageHasAllItsNamesAndTheReportItsTime(t *testing.T) {
	const at = "registry.qits.example.org/qits/"
	d := enginetest.New(t)
	digest := d.Load(at+"app:1", enginetest.Image{})
	d.Tag(at+"app:1", at+"app:2")
	d.Tag(at+"app:1", at+"other:1")

	start := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	host := &fakeHost{now: start}
	loop := newLoop(host, Options{Docker: engine.New(d.Socket)})
	loop.Take(&control.WantedList{Version: 1, Cleanup: &control.WantedCleanup{ImagePrefixes: []string{at}}})
	look := func(now time.Time) *control.ReportedManaged {
		t.Helper()
		host.mu.Lock()
		host.now = now
		host.mu.Unlock()
		loop.look(t.Context())
		var r control.ContainersReport
		loop.Add(&r)
		return r.Managed
	}
	got := look(start)
	if len(got.Images) != 1 {
		t.Fatalf("%+v", got.Images)
	}
	if im := got.Images[0]; !slices.Equal(im.Tags, []string{at + "app:1", at + "app:2", at + "other:1"}) || !slices.Contains(im.Digests, at+"app@"+digest) {
		t.Errorf("tags %q, digests %q", im.Tags, im.Digests)
	}
	if got.LookedAt == nil || !got.LookedAt.Equal(start) {
		t.Errorf("looked at %v", got.LookedAt)
	}
	// Another look that finds the same has a new time, and is no change that hurries.
	if got = look(start.Add(time.Minute)); !got.LookedAt.Equal(start.Add(time.Minute)) || host.changes != 1 {
		t.Errorf("looked at %v, %d changes", got.LookedAt, host.changes)
	}
	// One that fails is none.
	d.Fail("GET", "/images/json", 500, "broken")
	if got = look(start.Add(time.Hour)); !got.LookedAt.Equal(start.Add(time.Minute)) || len(got.Images) != 1 {
		t.Errorf("looked at %v", got.LookedAt)
	}
}

func TestANamePulledByItsDigestIsNoTag(t *testing.T) {
	im := engine.ListedImage{RepoTags: []string{"b/app@sha256:22", "b/app:1"}, RepoDigests: []string{"b/app@sha256:22", "a/app@sha256:11"}}
	if tags, digests := namesWith(im, false), namesWith(im, true); !slices.Equal(tags, []string{"b/app:1"}) || !slices.Equal(digests, []string{"a/app@sha256:11", "b/app@sha256:22"}) {
		t.Errorf("tags %q, digests %q", tags, digests)
	}
}
