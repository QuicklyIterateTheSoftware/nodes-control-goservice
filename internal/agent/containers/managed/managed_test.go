package managed

import (
	"context"
	"encoding/json"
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
func (h *fakeHost) Now() time.Time    { return h.now }
func (h *fakeHost) Changed() {
	h.mu.Lock()
	h.changes++
	h.mu.Unlock()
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
