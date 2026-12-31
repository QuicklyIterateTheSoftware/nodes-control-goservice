package server_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func swarmWithDirAbility(t *testing.T) (*testkit.Env, *machine) {
	t.Helper()
	e, alpha := oneManager(t)
	alpha.swarm.abilities = []any{"compare", "existing-secret", "healthy-since", "image-here", "live", "service-directories", "service-logs"}
	alpha.report(t)
	return e, alpha
}

func TestServiceDirectoriesAuthorizationAndResolution(t *testing.T) {
	e, alpha := swarmWithDirAbility(t)

	// Cross-project deployer (Core.Owner) can set any project and component.
	body := definition("d1", map[string]any{
		"name":      "app-one",
		"project":   "alpha-proj",
		"component": "web",
		"directories": []any{
			map[string]any{"name": "data", "path": "/var/lib/data"},
			map[string]any{"name": "cache", "path": "/var/cache/app", "readOnly": true, "shared": true, "cache": true},
		},
	})
	var got struct {
		ID          string
		Directories []struct {
			Name, Source, Path      string
			ReadOnly, Shared, Cache bool
		}
	}
	e.Must(t, testkit.Deployer, "PUT", servicesPath+"/"+cid(1), body, &got)
	if len(got.Directories) != 2 ||
		got.Directories[0].Source != "/srv/alpha-proj/web/data" || got.Directories[0].Path != "/var/lib/data" || got.Directories[0].ReadOnly || got.Directories[0].Shared || got.Directories[0].Cache ||
		got.Directories[1].Source != "/srv/alpha-proj/web/cache" || !got.Directories[1].ReadOnly || !got.Directories[1].Shared || !got.Directories[1].Cache {
		t.Fatalf("unexpected resolved directories: %+v", got.Directories)
	}

	// Wanted list carries resolved directories to the agent.
	list := alpha.take(t)
	if len(list.Services) != 1 {
		t.Fatalf("expected 1 wanted service, got %d", len(list.Services))
	}
	rawDef, _ := json.Marshal(list.Services[0].Definition)
	if !strings.Contains(string(rawDef), `"/srv/alpha-proj/web/data"`) {
		t.Fatalf("wanted definition missing resolved source: %s", rawDef)
	}

	// Ordinary service caller defaults project to its service_project when omitted.
	ordinary := "my-svc of beta-proj"
	body2 := definition("d1", map[string]any{
		"name":        "app-two",
		"component":   "worker",
		"directories": []any{map[string]any{"name": "state", "path": "/state"}},
	})
	e.Must(t, ordinary, "PUT", servicesPath+"/"+cid(2), body2, &got)
	if len(got.Directories) != 1 || got.Directories[0].Source != "/srv/beta-proj/worker/state" {
		t.Fatalf("ordinary caller default project failed: %+v", got.Directories)
	}

	// Ordinary service caller cannot specify another project (403 directory-refused).
	bodyOtherProj := definition("d1", map[string]any{
		"name":        "app-three",
		"project":     "other-proj",
		"component":   "worker",
		"directories": []any{map[string]any{"name": "state", "path": "/state"}},
	})
	e.Refused(t, 403, "directory-refused", ordinary, "PUT", servicesPath+"/"+cid(3), bodyOtherProj)
	e.Refused(t, 403, "directory-refused", ordinary, "POST", servicesPath+"/comparison", bodyOtherProj)

	// Ordinary service caller without a project in token is refused (403 directory-refused).
	e.Refused(t, 403, "directory-refused", "my-svc", "PUT", servicesPath+"/"+cid(3), body2)

	// Orchestrator gains no cross-project privileges on PUT /nodes/api/services (neither managed directories nor /srv binds).
	orchestratorOfQits := testkit.Orchestrator + " of qits"
	e.Refused(t, 403, "directory-refused", orchestratorOfQits, "PUT", servicesPath+"/"+cid(3), bodyOtherProj)
	e.Refused(t, 403, "directory-refused", orchestratorOfQits, "PUT", servicesPath+"/"+cid(3), definition("d1", map[string]any{
		"name":  "orch-cross-bind",
		"binds": []any{map[string]any{"source": "/srv/other-proj/worker/state", "path": "/state"}},
	}))
	e.Refused(t, 403, "directory-refused", testkit.Orchestrator, "PUT", servicesPath+"/"+cid(3), bodyOtherProj)

	// Validation: component required when directories non-empty; project required for cross-project deployer.
	e.Refused(t, 400, "invalid-request", testkit.Deployer, "PUT", servicesPath+"/"+cid(3), definition("d1", map[string]any{
		"name":        "no-comp",
		"project":     "qits",
		"directories": []any{map[string]any{"name": "data", "path": "/data"}},
	}))
	e.Refused(t, 400, "invalid-request", testkit.Deployer, "PUT", servicesPath+"/"+cid(3), definition("d1", map[string]any{
		"name":        "no-proj",
		"component":   "comp",
		"directories": []any{map[string]any{"name": "data", "path": "/data"}},
	}))
	// Invalid directory name (.. or /), refused Docker volumes, and duplicate mount target across binds/directories.
	e.Refused(t, 400, "invalid-request", testkit.Deployer, "PUT", servicesPath+"/"+cid(3), definition("d1", map[string]any{
		"name":        "bad-name",
		"project":     "qits",
		"component":   "comp",
		"directories": []any{map[string]any{"name": "..", "path": "/data"}},
	}))
	e.Refused(t, 400, "invalid-request", testkit.Deployer, "PUT", servicesPath+"/"+cid(3), definition("d1", map[string]any{
		"name":    "refused-vol",
		"volumes": []any{map[string]any{"name": "v1", "path": "/data"}},
	}))
	e.Refused(t, 400, "invalid-request", testkit.Deployer, "PUT", servicesPath+"/"+cid(3), definition("d1", map[string]any{
		"name":        "dup-target",
		"project":     "qits",
		"component":   "comp",
		"binds":       []any{map[string]any{"source": "/etc/ssl/certs", "path": "/data"}},
		"directories": []any{map[string]any{"name": "d1", "path": "/data"}},
	}))
}

func TestServiceDirectoriesExclusivityAndAgentAbility(t *testing.T) {
	e, alpha := oneManager(t)

	// Older acting manager without service-directories refuses requests with directories (409 agent-too-old).
	alpha.swarm.abilities = []any{"compare", "live"}
	alpha.report(t)
	reqA := definition("d1", map[string]any{
		"name":        "svc-a",
		"project":     "qits",
		"component":   "comp",
		"directories": []any{map[string]any{"name": "data", "path": "/data"}},
	})
	e.Refused(t, 409, "agent-too-old", testkit.Admin, "PUT", servicesPath+"/"+cid(1), reqA)
	e.Refused(t, 409, "agent-too-old", testkit.Admin, "POST", servicesPath+"/comparison", reqA)

	// Upgrade acting manager to advertise service-directories.
	alpha.swarm.abilities = []any{"compare", "live", "service-directories"}
	alpha.report(t)

	// First service mounts /srv/qits/comp/data exclusively (shared: false).
	putService(t, e, cid(1), 201, reqA)

	// Second service cannot mount the same directory (even if it sets shared: true).
	reqB := definition("d1", map[string]any{
		"name":        "svc-b",
		"project":     "qits",
		"component":   "comp",
		"directories": []any{map[string]any{"name": "data", "path": "/data", "shared": true}},
	})
	e.Refused(t, 409, "directory-in-use", testkit.Admin, "PUT", servicesPath+"/"+cid(2), reqB)

	// Update first service to shared: true (updating itself is allowed).
	reqAShared := definition("d2", map[string]any{
		"name":        "svc-a",
		"project":     "qits",
		"component":   "comp",
		"directories": []any{map[string]any{"name": "data", "path": "/data", "shared": true}},
	})
	putService(t, e, cid(1), 200, reqAShared)

	// Second service without shared: true is still refused.
	reqBExclusive := definition("d1", map[string]any{
		"name":        "svc-b",
		"project":     "qits",
		"component":   "comp",
		"directories": []any{map[string]any{"name": "data", "path": "/data", "shared": false}},
	})
	e.Refused(t, 409, "directory-in-use", testkit.Admin, "PUT", servicesPath+"/"+cid(2), reqBExclusive)

	// Second service with shared: true succeeds!
	putService(t, e, cid(2), 201, reqB)
}

func TestServiceSrvBindsAndContainerRootMountRefusal(t *testing.T) {
	e, _ := swarmWithDirAbility(t)

	// Swarm service binds refuse /srv, /srv/<project>, and /srv/<project>/<component> for all callers.
	for _, bad := range []string{"/srv", "/srv/qits", "/srv/qits/comp"} {
		body := definition("d1", map[string]any{
			"name":  "bad-bind",
			"binds": []any{map[string]any{"source": bad, "path": "/data"}},
		})
		e.Refused(t, 403, "directory-refused", testkit.Admin, "PUT", servicesPath+"/"+cid(1), body)
		e.Refused(t, 403, "directory-refused", testkit.Deployer, "PUT", servicesPath+"/"+cid(1), body)
	}

	// Ordinary service caller cannot bind /srv/<other-project>/<comp>/<name>.
	e.Refused(t, 403, "directory-refused", "my-svc of alpha", "PUT", servicesPath+"/"+cid(1), definition("d1", map[string]any{
		"name":  "cross-bind",
		"binds": []any{map[string]any{"source": "/srv/beta/comp/data", "path": "/data"}},
	}))
	// Same project 3-segment bind is allowed.
	e.Must(t, "my-svc of alpha", "PUT", servicesPath+"/"+cid(1), definition("d1", map[string]any{
		"name":  "own-bind",
		"binds": []any{map[string]any{"source": "/srv/alpha/comp/data", "path": "/data"}},
	}), nil)

	// Container mounts of /srv and bare /srv/<project> are unconditionally refused (qits-5999 AC 8).
	withDocker(t, e, 2, "beta", 4000)
	e.Refused(t, 403, "directory-refused", ofQits, "PUT", containersPath+"/"+cid(10), request(100, mounting(directory("/srv", "/all"))))
	e.Refused(t, 403, "directory-refused", ofQits, "PUT", containersPath+"/"+cid(11), request(100, mounting(directory("/srv/qits", "/all"))))
	// Subdirectory below /srv/qits/ is still allowed.
	putAs(t, e, ofQits, cid(11), request(100, mounting(directory("/srv/qits/qits-workspaces/node-work", "/work"))))
}

func TestServiceLiveMountsReported(t *testing.T) {
	e, alpha := swarmWithDirAbility(t)
	putService(t, e, cid(1), 201, definition("d1", map[string]any{
		"name":        "app-live",
		"project":     "qits",
		"component":   "comp",
		"directories": []any{map[string]any{"name": "data", "path": "/data"}},
	}))
	alpha.swarm.services = []any{map[string]any{
		"id": cid(1), "name": "app-live", "generation": 1, "state": "running", "image": "example:1", "replicas": 1, "running": 1, "tasks": []any{},
		"live": map[string]any{
			"labels": map[string]any{}, "image": "example:1", "replicas": 1, "ports": []any{}, "networks": []any{}, "dns": []any{},
			"mounts":    []any{map[string]any{"type": "bind", "source": "/srv/qits/comp/data", "target": "/data", "readOnly": false}},
			"updatedAt": nil,
		},
	}}
	alpha.report(t)

	var got struct {
		Live *struct {
			Mounts []struct {
				Type, Source, Target string
				ReadOnly             bool
			}
		}
	}
	e.Must(t, testkit.Admin, "GET", servicesPath+"/"+cid(1), nil, &got)
	if got.Live == nil || len(got.Live.Mounts) != 1 ||
		got.Live.Mounts[0].Type != "bind" || got.Live.Mounts[0].Source != "/srv/qits/comp/data" || got.Live.Mounts[0].Target != "/data" {
		t.Fatalf("unexpected live mounts: %+v", got.Live)
	}

	// Verify abilities list on swarm includes service-directories.
	var swarms []struct {
		Abilities []string
	}
	e.Must(t, testkit.Admin, "GET", "/nodes/api/swarms", nil, &swarms)
	if len(swarms) != 1 || !slices.Contains(swarms[0].Abilities, "service-directories") {
		t.Fatalf("expected service-directories ability on swarm, got %+v", swarms)
	}
}
