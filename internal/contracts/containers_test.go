package contracts_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	containerID = "0c000000-0000-4000-8000-000000000001"
	otherID     = "0c000000-0000-4000-8000-000000000002"
	questionID  = "0d000000-0000-4000-8000-000000000001"

	containersPath = "/nodes/api/containers"
	wantedPath     = "/nodes/api/agent/containers"

	// serviceOfQits is who the test kit calls as for service.
	serviceOfQits = "qits-workspaces of qits"

	// The secrets of every request here. Only a request in golden-masters/index.json may have them.
	secretValue    = "not-a-real-token"
	secretPassword = "not-a-real-password"

	imageDigest = "registry.example.org/workspace@sha256:8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"
)

// inspectDocument is as the agent sends it: it has blanked the secret. hash is what the report has of it.
func inspectDocument(status string, exitCode int) (document, hash string) {
	document = fmt.Sprintf(`{"Id":"5a1f0c","Name":"/nodes-%s","State":{"Status":"%s","Running":%t,"ExitCode":%d},`+
		`"Config":{"Image":"registry.example.org/workspace:1","Env":["LOG_LEVEL=info","TOKEN=***"]}}`, containerID, status, status == "running", exitCode)
	sum := sha256.Sum256([]byte(document))
	return document, hex.EncodeToString(sum[:])
}

// containerRequest has every kind of field. The index has the same one.
func containerRequest() map[string]any {
	return map[string]any{
		"consumer": "qits-workspaces", "reference": "workspace 17", "memoryMb": 2048,
		"image": "registry.example.org/workspace:1", "registryLogin": map[string]any{"username": "puller", "password": secretPassword},
		"entrypoint": []any{"/usr/bin/run"}, "command": []any{"serve"}, "workingDirectory": "/workspace", "user": "1000:1000", "groups": []any{"44"},
		"environment": map[string]any{"LOG_LEVEL": "info"}, "secrets": map[string]any{"TOKEN": secretValue},
		"network": "workspaces", "devices": []any{"/dev/fuse"}, "restart": map[string]any{"policy": "on-failure", "maximumRetries": 3},
		"init": true, "sharedMemoryMb": 256, "stopTimeoutSeconds": 30, "dropCapabilities": true, "noNewPrivileges": true,
	}
}

// withDirectory has the request mount a directory of the project qits too, which only a service of it may.
func withDirectory(r map[string]any) {
	r["directories"] = []any{map[string]any{"source": "/srv/qits/workspaces/17", "path": "/data", "readOnly": false, "create": true}}
}

// builderRequest has what a container gets that only an agent with these abilities can make. The index has the same one.
func builderRequest() map[string]any {
	return map[string]any{
		"consumer": "qits-release", "reference": "image builder", "memoryMb": 4096, "swapMb": 2048, "image": "registry.example.org/tools:1", "user": "1001", "init": true,
		"dropCapabilities": true, "imageBuilds": true, "processSandbox": true, "tmpfs": []any{map[string]any{"path": "/go-tmp", "sizeMb": 2048}},
	}
}

// able has laptop's agent know what the builder needs.
func (d *docker) able(t *testing.T) {
	t.Helper()
	d.member = map[string]any{"abilities": []any{"tmpfs", "swap", "process-sandbox", "keep-on-pull-failure", "terminal", "managed-directories"}}
	d.report(t)
}

// docker is the second process of laptop's agent.
type docker struct {
	*platform
	key                 string
	revision            int64
	generation, change  int64
	volume              string // the id of the container's own one
	containers, volumes []any
	member              map[string]any // of the report: what laptop is in a swarm
}

func (d *docker) headers(t *testing.T, more ...string) []string {
	return d.Agent(t, testkit.ID(2), "laptop", more...)
}

// free has laptop report that much free memory.
func (d *docker) free(t *testing.T, mb int64) {
	t.Helper()
	total := (mb + 2048) << 20 // the machine keeps 2 GiB
	d.Must(t, "", "PUT", "/nodes/api/agent/resources", map[string]any{
		"memory": map[string]any{"totalBytes": total, "availableBytes": total, "usedBytes": 0},
		"cpu":    map[string]any{"cores": 4, "busyPercent": 12.5}, "fileSystems": []any{}, "unmeasurableMountPoints": []any{},
	}, nil, d.headers(t)...)
}

func (d *docker) report(t *testing.T) {
	t.Helper()
	body := map[string]any{
		"agentVersion": testkit.AgentVersion, "sealingKey": d.key, "revision": d.revision,
		"docker":     map[string]any{"version": "29.1", "swarm": "worker", "kvm": false, "architecture": "amd64"},
		"containers": append([]any{}, d.containers...), "volumes": append([]any{}, d.volumes...), "directories": true,
		"abilities": []any{"keep-on-pull-failure", "managed-directories"},
	}
	maps.Copy(body, d.member)
	d.Must(t, "", "PUT", wantedPath, body, nil, d.headers(t)...)
}

// take reads the wanted list, and the next report has carried it out.
func (d *docker) take(t *testing.T) {
	t.Helper()
	var list apigen.WantedList
	d.Must(t, "", "GET", wantedPath, nil, &list, d.headers(t)...)
	d.revision = list.Revision
	for _, c := range list.Containers {
		d.generation, d.change = c.Generation, c.MemoryChange
		for _, v := range c.Spec.Volumes {
			d.volume = v.ID
			d.volumes = []any{map[string]any{"id": v.ID, "name": v.Name, "dockerName": v.DockerName, "consumer": c.Consumer, "shared": false, "sizeBytes": 73400320}}
		}
	}
}

func (d *docker) request(t *testing.T, change func(map[string]any)) {
	t.Helper()
	d.requestAs(t, testkit.Admin, change)
}

func (d *docker) requestAs(t *testing.T, caller string, change func(map[string]any)) {
	t.Helper()
	body := containerRequest()
	if change != nil {
		change(body)
	}
	d.Must(t, caller, "PUT", containersPath+"/"+containerID, body, nil)
}

// seedLegacyVolumes attaches pre-existing legacy Docker volumes directly in PostgreSQL so contract states for
// existing containers, volume/orphan removal, and agent wanted-list pacts remain covered while PUT refuses new volumes.
func (d *docker) seedLegacyVolumes(t *testing.T, id string, withShared bool) {
	t.Helper()
	if withShared {
		sharedID, err := uuid.NewRandomFromReader(d.Random)
		if err != nil {
			t.Fatal(err)
		}
		d.Exec(t, `INSERT INTO shared_volume (id, node_id, name) VALUES ($1, $2, 'maven') ON CONFLICT (node_id, name) DO NOTHING`, sharedID.String(), testkit.ID(2))
		d.Exec(t, `UPDATE container SET spec = jsonb_set(spec, '{sharedVolumes}', '[{"name":"maven","path":"/maven","readOnly":true,"subpath":"repository"}]'::jsonb) WHERE id = $1`, id)
	}
	volID, err := uuid.NewRandomFromReader(d.Random)
	if err != nil {
		t.Fatal(err)
	}
	dockerName := "nodes-" + id + "-work"
	d.Exec(t, `INSERT INTO container_volume (id, node_id, container_id, name, docker_name, consumer, changed_revision)
		VALUES ($1, $2, $3, 'work', $4, 'qits-workspaces', (SELECT revision FROM workload))`,
		volID.String(), testkit.ID(2), id, dockerName)
	d.Exec(t, `UPDATE container SET spec = jsonb_set(spec, '{volumes}', '[{"name":"work","path":"/workspace","subpath":"tree"}]'::jsonb) WHERE id = $1`, id)
}

// says has laptop take the wanted list and report its container in a state.
func (d *docker) says(t *testing.T, state string, more map[string]any) {
	t.Helper()
	d.take(t)
	c := map[string]any{"id": containerID, "generation": d.generation, "consumer": "qits-workspaces", "state": state, "health": "none", "startedAt": nil,
		"finishedAt": nil, "exitCode": nil, "outOfMemory": false, "image": "registry.example.org/workspace:1", "imageDigest": nil, "memoryUsedBytes": nil,
		"problem": nil, "pull": nil, "inspectHash": nil}
	maps.Copy(c, more)
	d.containers = []any{c}
	d.report(t)
}

// made is says of a container that Docker has: with its image, its start and its inspect document.
func (d *docker) made(t *testing.T, state, status string, exitCode int, more map[string]any) {
	t.Helper()
	document, hash := inspectDocument(status, exitCode)
	all := map[string]any{"startedAt": d.Clock.Now(), "inspectHash": hash, "imageDigest": imageDigest}
	maps.Copy(all, more)
	d.says(t, state, all)
	d.Must(t, "", "PUT", wantedPath+"/"+containerID+"/inspect", document, nil, d.headers(t, "Inspect-Hash", hash)...)
}

func (d *docker) runs(t *testing.T) {
	t.Helper()
	d.take(t)
	d.made(t, "running", "running", 0, map[string]any{"health": "healthy", "memoryUsedBytes": 512 << 20, "limitMb": 2048, "limitChange": d.change})
}

func (d *docker) stops(t *testing.T) {
	t.Helper()
	d.Must(t, testkit.Admin, "POST", containersPath+"/"+containerID+"/stop", nil, nil)
	d.made(t, "stopped", "exited", 143, map[string]any{"finishedAt": d.Clock.Now(), "exitCode": 143})
}

// answer has laptop answer questions about logs until ctx ends or the state is left.
func (d *docker) answer(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	d.leave = cancel
	agent, err := d.Nodes.Authenticate(ctx, testkit.Sign(t, "laptop", d.Claims(testkit.ID(2))), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	var page apigen.ContainerLogs
	if err := json.Unmarshal([]byte(`{"lines":[{"at":"2026-01-05T08:00:00.000000001Z","stream":"stdout","text":"listening on port 8080"},
		{"at":"2026-01-05T08:00:01Z","stream":"stderr","text":"no configuration, using the defaults"}],"nextCursor":"1767600001000000000-1","problem":null}`), &page); err != nil {
		t.Fatal(err)
	}
	go func() {
		tag := ""
		for {
			list, err := d.Nodes.Wanted(ctx, agent, tag, nodes.MaxWait)
			if err != nil {
				return // the state was left
			}
			if list == nil {
				continue
			}
			tag = list.Tag
			for _, q := range list.List.Logs {
				if d.Nodes.AnswerLogs(ctx, agent, q.ID, page) != nil {
					return
				}
			}
		}
	}()
}

// twoMinutesAgo does what it does two minutes ago, and nobody has heard of laptop since.
func (p *platform) twoMinutesAgo(do func()) {
	now := p.Clock.Now()
	p.Clock.Set(now.Add(-2 * time.Minute))
	do()
	p.Clock.Set(now)
}

// withDocker is laptop with Docker and free memory.
func withDocker(t *testing.T, e *platform) *docker {
	t.Helper()
	d := &docker{platform: e, key: testkit.Key("a sealing key")}
	d.free(t, 8192)
	d.report(t)
	return d
}

// containerStates are the provider states of the containers. laptop has Docker, and nobody else.
func containerStates(t *testing.T, e *platform, laptop func() *docker) map[string]func() map[string]any {
	params := func(caller string, more ...string) map[string]any {
		out := map[string]any{"container": containerID}
		if caller != "" {
			out["authorization"] = caller
		}
		for i := 0; i < len(more); i += 2 {
			out[more[i]] = more[i+1]
		}
		return out
	}
	running := func() *docker {
		d := laptop()
		d.request(t, nil)
		d.seedLegacyVolumes(t, containerID, true)
		d.runs(t)
		return d
	}
	stopped := func() *docker {
		d := running()
		d.stops(t)
		return d
	}
	givenUp := func() *docker {
		d := running()
		d.Must(t, testkit.Admin, "DELETE", containersPath+"/"+containerID, nil, nil)
		return d
	}
	away := func(do func() *docker) { e.twoMinutesAgo(func() { do() }) }
	const byAdmin = ", asked by an admin"
	of := func(token string) map[string]any {
		return map[string]any{"agentToken": token, "container": containerID, "question": questionID}
	}
	ofTerm := func(token string) map[string]any {
		m := of(token)
		m["terminal"] = noTerminal
		return m
	}
	const byAgent = "containers, asked by the agent of their node"
	recurring := func() map[string]any {
		running()
		var added struct{ ID string }
		e.Must(t, testkit.Admin, "POST", "/nodes/api/nodes/laptop/maintenance/schedules",
			map[string]any{"start": "00:00", "end": "00:00", "zone": "UTC", "reason": "backups", "containers": "stop"}, &added)
		return params(admin, "node", "laptop", "schedule", added.ID)
	}
	return map[string]func() map[string]any{
		"a node with Docker" + byAdmin:                               func() map[string]any { laptop(); return params(admin, "node", "laptop") },
		"a node with Docker, asked by a service of the project qits": func() map[string]any { laptop(); return params(service) },
		"a node with Docker, asked by a service of the project qits for a directory of another project": func() map[string]any {
			laptop()
			return params(service)
		},
		"a node with Docker, asked by qits-orchestrator for a directory of another project": func() map[string]any {
			laptop()
			return params(orchestrator)
		},
		"a node whose agent knows the process sandbox, asked by a service of the project qits": func() map[string]any {
			laptop().able(t)
			return params(service)
		},
		"a node with allotments" + byAdmin: func() map[string]any {
			d := laptop()
			d.requestAs(t, serviceOfQits, nil)
			d.runs(t)
			for service, percent := range map[string]int{"dev-qits-release": 40, "qits-workspaces": 55} {
				d.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/allotments/"+service, map[string]any{"percent": percent}, nil)
			}
			d.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/allotments", map[string]any{"state": "on"}, nil)
			return params(admin, "node", "laptop", "service", "dev-qits-release")
		},
		"a node in maintenance" + byAdmin: func() map[string]any {
			running()
			var added struct{ ID string }
			d := e.Env
			d.Must(t, testkit.Admin, "POST", "/nodes/api/nodes/laptop/maintenance/schedules",
				map[string]any{"days": []any{"SUN"}, "start": "03:00", "end": "05:00", "zone": "Europe/Berlin", "reason": "backups"}, &added)
			d.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/maintenance", map[string]any{"until": "4h", "reason": "kernel upgrade", "containers": "stop"}, nil)
			return params(admin, "node", "laptop", "other", otherID, "schedule", added.ID)
		},
		"a node whose health check fails" + byAdmin: func() map[string]any {
			d := running()
			d.member = map[string]any{"health": []any{map[string]any{"check": "disk",
				"problem": "the disk of /var/lib/docker has 3 GiB free. Below 5 GiB it takes nothing new, until it has 8 GiB again"}}}
			d.report(t)
			return params(admin, "node", "laptop")
		},
		"a node whose recurring maintenance holds" + byAdmin:                                recurring,
		"a node whose recurring maintenance holds" + byAdmin + " for this occurrence":       recurring,
		"a node whose recurring maintenance holds" + byAdmin + " for the occurrence before": recurring,
		"a node whose recurring maintenance holds" + byAdmin + " for one that is no time":   recurring,
		"a running container" + byAdmin: func() map[string]any {
			running()
			return params(admin, "node", "laptop", "volume", "work")
		},
		"a running container whose node answers for its logs" + byAdmin: func() map[string]any {
			running().answer(t)
			return params(admin)
		},
		"a running container whose node does not answer for its logs" + byAdmin: func() map[string]any {
			running()
			e.now.Store(e.hasty)
			return params(admin)
		},
		"a container with usage series" + byAdmin: func() map[string]any {
			d := laptop()
			d.requestAs(t, "dev-qits-release", nil)
			d.runs(t)
			t0 := e.Clock.Now().UTC().Add(-10 * time.Second).Truncate(time.Second)
			t1 := t0.Add(5 * time.Second)
			pt := func(at time.Time, cpu, mem int64) map[string]any {
				return map[string]any{
					"at": at.Format(time.RFC3339), "cpuMs": cpu, "memoryBytes": mem, "readBytes": 4096, "writeBytes": 8192,
					"waitCpuMs": 1, "waitDiskMs": 2, "waitMemoryMs": 0,
					"nodeCpuMs": 500, "nodeMemoryBytes": 4 << 30, "nodeReadBytes": 16384, "nodeWriteBytes": 32768,
					"nodeWaitCpuMs": 3, "nodeWaitDiskMs": 4, "nodeWaitMemoryMs": 0,
				}
			}
			d.Must(t, "", "PUT", "/nodes/api/agent/container-usage", map[string]any{
				"node": nil, "containers": []any{},
				"series": []any{map[string]any{
					"container": containerID, "consumer": "qits-release", "startedAt": t0.Format(time.RFC3339), "endedAt": t1.Format(time.RFC3339),
					"cores": 4, "nodeMemoryBytes": 16 << 30, "diskMeasured": true,
					"points": []any{pt(t0, 100, 128<<20), pt(t1, 250, 256<<20)},
				}},
			}, nil, d.headers(t)...)
			return params(admin)
		},
		"a container with usage series, asked by another service": func() map[string]any {
			d := laptop()
			d.requestAs(t, "dev-qits-release", nil)
			d.runs(t)
			t0 := e.Clock.Now().UTC().Add(-5 * time.Second).Truncate(time.Second)
			d.Must(t, "", "PUT", "/nodes/api/agent/container-usage", map[string]any{
				"node": nil, "containers": []any{},
				"series": []any{map[string]any{
					"container": containerID, "consumer": "qits-release", "startedAt": t0.Format(time.RFC3339),
					"cores": 4, "nodeMemoryBytes": 16 << 30, "diskMeasured": true,
					"points": []any{map[string]any{
						"at": t0.Format(time.RFC3339), "cpuMs": 100, "memoryBytes": 128 << 20, "readBytes": 4096, "writeBytes": 8192,
						"waitCpuMs": 1, "waitDiskMs": 2, "waitMemoryMs": 0,
						"nodeCpuMs": 500, "nodeMemoryBytes": 4 << 30, "nodeReadBytes": 16384, "nodeWriteBytes": 32768,
						"nodeWaitCpuMs": 3, "nodeWaitDiskMs": 4, "nodeWaitMemoryMs": 0,
					}},
				}},
			}, nil, d.headers(t)...)
			return params(service)
		},
		"a stopped container" + byAdmin: func() map[string]any { stopped(); return params(admin, "volume", "work") },
		"a container that ended by itself" + byAdmin: func() map[string]any {
			d := running()
			d.made(t, "exited", "exited", 137, map[string]any{"finishedAt": e.Clock.Now(), "exitCode": 137, "outOfMemory": true})
			return params(admin)
		},
		"a container that failed" + byAdmin: func() map[string]any {
			d := laptop()
			d.request(t, nil)
			d.says(t, "failed", map[string]any{"problem": "the image cannot be pulled: manifest unknown"})
			return params(admin)
		},
		"a container whose image is being pulled" + byAdmin: func() map[string]any {
			d := laptop()
			d.request(t, nil)
			d.says(t, "pulling", map[string]any{"pull": map[string]any{"layers": 7, "layersDone": 3, "bytes": 104857600, "bytesDone": 52428800}})
			return params(admin)
		},
		"a running container whose lower memory limit waits" + byAdmin: func() map[string]any {
			d := running()
			d.Must(t, testkit.Admin, "PUT", containersPath+"/"+containerID+"/memory", map[string]any{"memoryMb": 128}, nil)
			d.made(t, "running", "running", 0, map[string]any{"health": "healthy", "memoryUsedBytes": 512 << 20, "limitMb": 2048, "limitChange": d.change,
				"problem": "its memory limit goes down to 128 MiB once that kills nothing: 430 MiB are in use that cannot be taken back, and 32 MiB more have to stay free"})
			return params(admin)
		},
		"a container that its node has not heard of" + byAdmin: func() map[string]any {
			laptop().request(t, nil)
			return params(admin)
		},
		"a container without volumes" + byAdmin: func() map[string]any {
			laptop().request(t, nil)
			return params(admin, "volume", "work")
		},
		"a container that was given up" + byAdmin: func() map[string]any {
			d := givenUp()
			return params(admin, "node", "laptop", "volume", "work", "orphan", d.volume)
		},
		"a running container on a node that is away" + byAdmin: func() map[string]any { away(running); return params(admin) },
		"a stopped container on a node that is away" + byAdmin: func() map[string]any { away(stopped); return params(admin) },
		"a running container on a node without free memory" + byAdmin: func() map[string]any {
			// Its agent knows all it can be asked for, and its container has little, so that memory is what every request lacks.
			d := laptop()
			d.able(t)
			d.request(t, func(r map[string]any) { r["memoryMb"] = 1024 })
			d.take(t)
			d.made(t, "running", "running", 0, map[string]any{"health": "healthy", "memoryUsedBytes": 512 << 20, "limitMb": 1024, "limitChange": d.change})
			d.free(t, 1024)
			return params(admin, "other", otherID)
		},
		"a node whose requests for containers are too large together" + byAdmin: func() map[string]any {
			running().Exec(t, `UPDATE container SET spec = jsonb_set(spec, '{environment,LARGE}', to_jsonb(repeat('x', 3 << 20)))`)
			return map[string]any{"authorization": admin, "other": otherID}
		},
		"a stopped container on a node without free memory" + byAdmin: func() map[string]any { stopped().free(t, 1024); return params(admin) },
		"a stopped container whose secrets its node cannot open any more" + byAdmin: func() map[string]any {
			d := stopped()
			d.key = testkit.Key("another sealing key")
			d.report(t)
			return params(admin)
		},
		"an orphan that nobody gave up" + byAdmin: func() map[string]any {
			d := laptop()
			d.volumes = []any{map[string]any{"id": otherID, "name": "work", "dockerName": "nodes-" + containerID + "-work", "consumer": "qits-workspaces",
				"shared": false, "sizeBytes": 73400320}}
			d.report(t)
			return map[string]any{"authorization": admin, "node": "laptop", "orphan": otherID}
		},
		"the live stream, while the service has no database": func() map[string]any {
			e.now.Store(e.broken)
			return map[string]any{"authorization": admin}
		},
		"no such container" + byAdmin: func() map[string]any { laptop(); return params(admin, "node", "laptop", "volume", "work") },
		"no such node for containers" + byAdmin: func() map[string]any {
			laptop()
			return params(admin, "node", "nowhere")
		},
		"containers, asked by an admin with wrong values": func() map[string]any { running(); return params(admin, "node", "laptop") },
		"containers, asked without a sign-in": func() map[string]any {
			running()
			return params("", "node", "laptop", "volume", "work")
		},
		"containers, asked by somebody without a role": func() map[string]any {
			running()
			return params(nobody, "node", "laptop", "volume", "work")
		},

		// The second process of the agent. Its list has one of everything, so that a consumer can bind all its fields.
		byAgent: func() map[string]any {
			d := laptop()
			d.requestAs(t, serviceOfQits, withDirectory)
			d.seedLegacyVolumes(t, containerID, true)
			d.runs(t)
			d.volumes = append(d.volumes, map[string]any{"id": otherID, "name": "work", "dockerName": "nodes-" + otherID + "-work", "consumer": "qits-workspaces",
				"shared": false, "sizeBytes": nil})
			d.report(t)
			d.Must(t, testkit.Admin, "DELETE", "/nodes/api/orphans/laptop/volume/"+otherID, nil, nil)
			e.Exec(t, "INSERT INTO log_question (id, container_id, node_id, cursor, lines, asked_at) VALUES ($1, $2, $3, '1767600001000000000-1', 200, $4)",
				questionID, containerID, testkit.ID(2), e.Clock.Now())
			out := of(agent)
			out["node"] = testkit.ID(2) // the network of the list has its id
			return out
		},
		"a builder of images, asked by the agent of its node": func() map[string]any {
			d := laptop()
			d.able(t)
			d.Must(t, serviceOfQits, "PUT", containersPath+"/"+containerID, builderRequest(), nil)
			return map[string]any{"agentToken": agent, "container": containerID, "node": testkit.ID(2)}
		},
		byAgent + " that has the list already": func() map[string]any {
			d := running()
			_, header, _ := e.Call(t, "", "GET", wantedPath, nil, d.headers(t)...)
			return map[string]any{"agentToken": agent, "etag": header.Get("ETag")}
		},
		byAgent + " with wrong values":                    func() map[string]any { running(); return of(agent) },
		byAgent + " whose clock is ten minutes slow":      func() map[string]any { running(); return ofTerm(agentWrongClock) },
		"no such container, asked by the agent of a node": func() map[string]any { laptop(); return ofTerm(agent) },
		byAgent + " with a token that was used": func() map[string]any {
			d := running()
			token := d.headers(t)
			e.Must(t, "", "GET", wantedPath, nil, nil, token...)
			e.usedToken.Store(token[1])
			return ofTerm(agentUsedToken)
		},
		"containers of a node that was removed, asked by its agent": func() map[string]any {
			running()
			e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
			return ofTerm(agent)
		},
		byAgent + ", while qits-observability does not answer": func() map[string]any {
			running()
			e.Nodes.Usage = func(context.Context, nodes.UsageOf) error { return errors.New("no answer") }
			return ofTerm(agent)
		},
		"containers, asked too often by the agent of their node": func() map[string]any {
			running()
			e.now.Store(e.busy)
			return ofTerm(agent)
		},
	}
}
