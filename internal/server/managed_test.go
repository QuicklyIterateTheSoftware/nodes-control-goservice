package server_test

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/config"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestNodeManagedListsAndSecretsContainOnlyNames(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)

	// Older agent (no managed field in report) -> all four endpoints return empty arrays.
	for _, kind := range []string{"images", "volumes", "configs", "secrets"} {
		code, _, raw := e.Call(t, "qits:agent", "GET", "/nodes/api/nodes/alpha/"+kind, nil)
		if code != 200 || !strings.Contains(string(raw), `"`+kind+`":[]`) {
			t.Fatalf("empty %s: %d %s", kind, code, raw)
		}
	}

	// Unknown node -> 404; unauthenticated -> 401; unauthorized -> 403.
	if code, _, _ := e.Call(t, "qits:agent", "GET", "/nodes/api/nodes/missing/images", nil); code != 404 {
		t.Fatalf("unknown node = %d, want 404", code)
	}
	if code, _, _ := e.Call(t, "", "GET", "/nodes/api/nodes/alpha/secrets", nil); code != 401 {
		t.Fatalf("unauthenticated = %d, want 401", code)
	}
	if code, _, _ := e.Call(t, "qits:stranger", "GET", "/nodes/api/nodes/alpha/secrets", nil); code != 403 {
		t.Fatalf("stranger = %d, want 403", code)
	}

	// Request a managed container with a secret so its secret name is unioned into /secrets.
	const secretVal = "TOP-SECRET-DB-PASS-999"
	put(t, e, cid(1), request(100, map[string]any{
		"image":   "registry.qits.example.org/qits/app:1",
		"secrets": map[string]string{"DB_PASSWORD": secretVal},
	}))

	// Agent reports managed platform objects (images, volumes, configs, secrets).
	reportBody := map[string]any{
		"agentVersion": testkit.AgentVersion,
		"sealingKey":   alpha.key(),
		"revision":     1,
		"docker":       map[string]any{"version": "29.1.0", "swarm": "manager", "kvm": false, "architecture": "amd64"},
		"containers":   []any{},
		"volumes":      []any{},
		"abilities":    []string{"tmpfs", "swap", "process-sandbox", "terminal"},
		"managed": map[string]any{
			"images": []map[string]any{{
				"id": "sha256:1111", "repository": "registry.qits.example.org/qits/app", "tag": "1",
				"digest": "sha256:aaaa", "sizeBytes": 12345, "createdAt": "2026-12-29T00:00:00Z", "containers": 1,
			}},
			"volumes": []map[string]any{{
				"name": "nodes-c1-data", "driver": "local", "mountpoint": "/var/lib/docker/volumes/nodes-c1-data/_data",
				"sizeBytes": 4096, "unused": false, "kind": "container", "usedBy": []string{"nodes-c1"},
			}},
			"configs": []map[string]any{{
				"id": "cfg1", "name": "app-config", "createdAt": "2026-12-29T00:00:00Z", "updatedAt": "2026-12-29T00:00:00Z",
				"usedBy": []string{"app-svc"},
			}},
			"secrets": []map[string]any{{"name": "swarm-api-key"}},
		},
	}
	e.Must(t, "", "PUT", wantedPath, reportBody, nil, alpha.headers(t)...)

	var images struct {
		Images []struct {
			ID, Repository, Tag string
			Containers          int
		}
	}
	e.Must(t, "qits:agent", "GET", "/nodes/api/nodes/alpha/images", nil, &images)
	if len(images.Images) != 1 || images.Images[0].Repository != "registry.qits.example.org/qits/app" || images.Images[0].Containers != 1 {
		t.Fatalf("images = %+v", images)
	}

	var volumes struct {
		Volumes []struct {
			Name, Kind string
			Unused     bool
			UsedBy     []string
		}
	}
	e.Must(t, "qits:agent", "GET", "/nodes/api/nodes/alpha/volumes", nil, &volumes)
	if len(volumes.Volumes) != 1 || volumes.Volumes[0].Name != "nodes-c1-data" || volumes.Volumes[0].Kind != "container" || volumes.Volumes[0].Unused {
		t.Fatalf("volumes = %+v", volumes)
	}

	var configs struct {
		Configs []struct {
			ID, Name string
			UsedBy   []string
		}
	}
	e.Must(t, "qits:agent", "GET", "/nodes/api/nodes/alpha/configs", nil, &configs)
	if len(configs.Configs) != 1 || configs.Configs[0].Name != "app-config" {
		t.Fatalf("configs = %+v", configs)
	}

	// AC #4: Secrets must contain ONLY {"name": "..."} and NEVER any value, id, or label!
	code, _, raw := e.Call(t, "qits:agent", "GET", "/nodes/api/nodes/alpha/secrets", nil)
	if code != 200 {
		t.Fatalf("secrets status = %d: %s", code, raw)
	}
	if strings.Contains(string(raw), secretVal) {
		t.Fatalf("secret value leaked in response: %s", raw)
	}
	var rawSecrets struct {
		Secrets []map[string]any `json:"secrets"`
	}
	if err := json.Unmarshal(raw, &rawSecrets); err != nil {
		t.Fatal(err)
	}
	if len(rawSecrets.Secrets) != 2 {
		t.Fatalf("secrets = %s, want 2 (DB_PASSWORD and swarm-api-key)", raw)
	}
	var names []string
	for _, entry := range rawSecrets.Secrets {
		if len(entry) != 1 {
			t.Fatalf("secret entry has extra keys (must have ONLY name): %+v", entry)
		}
		name, ok := entry["name"].(string)
		if !ok || name == "" {
			t.Fatalf("secret entry missing name: %+v", entry)
		}
		names = append(names, name)
	}
	if strings.Join(names, ",") != "DB_PASSWORD,swarm-api-key" {
		t.Fatalf("secret names = %v, want [DB_PASSWORD swarm-api-key]", names)
	}
}

func TestGlancesImagePinIsReported(t *testing.T) {
	e := testkit.Start(t)
	e.Nodes.GlancesImage = config.GlancesImage(testkit.Domain)

	var got struct {
		Pins []struct {
			Image, Version string
			Targets        []struct{ Name, Reason string }
		}
	}
	e.Must(t, "qits:agent", "GET", "/nodes/api/pins/images", nil, &got)
	found := false
	for _, p := range got.Pins {
		if p.Image == "hub/nicolargo/glances" && p.Version != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("glances image not pinned in /nodes/api/pins/images: %+v", got.Pins)
	}
}
