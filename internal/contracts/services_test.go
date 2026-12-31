package contracts_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	serviceID      = "0e100000-0000-4000-8000-000000000001"
	otherServiceID = "0e100000-0000-4000-8000-000000000002"

	servicesPath = "/nodes/api/services"

	// The content of the secret file of every request here, which is as secret as secretValue and secretPassword.
	secretContent = "not-a-real-key"

	// What Docker calls the swarm, its two machines, and the tasks of the two versions.
	swarmID      = "qv1t2x0k9m3c7r5b8n4d6f0gh"
	laptopInIt   = "l4p7t0p1k9m3c7r5b8n4d6f0g"
	platformInIt = "p1a7f0r2m9m3c7r5b8n4d6f0g"
	firstTask    = "t1k9m3c7r5b8n4d6f0ghw2x5y"
	secondTask   = "t2k9m3c7r5b8n4d6f0ghw2x5y"

	firstContainer  = "3f1c0a9be27d4586b1c0f3e2d4a5968778695a4d2e3f0c1b6854d72eb9a0c1f3"
	secondContainer = "7a2d1b8cf36e4597a2d1e4f3c5b6a79889a7b6c5f3e4d1a27954e63fc8b1d2a4"

	firstImage  = "registry.example.org/example:1"
	secondImage = "registry.example.org/example:2"
	application = "dev:example"
)

// serviceRequest has every kind of field. The index has the same one, for both versions.
func serviceRequest(version int) map[string]any {
	return map[string]any{
		"consumer": "qits-deployments", "swarm": "laptop", "name": "dev-example", "deployment": fmt.Sprintf("deployment-%d", version), "replicas": 1,
		"image": fmt.Sprintf("registry.example.org/example:%d", version), "node": "laptop",
		"registryLogin": map[string]any{"username": "puller", "password": secretPassword}, "memoryMb": 256, "init": true,
		"entrypoint": []any{"/usr/bin/run"}, "command": []any{"serve"}, "workingDirectory": "/srv", "user": "1000:1000", "groups": []any{"44"},
		"environment": map[string]any{"LOG_LEVEL": "info", "VERSION": fmt.Sprint(version)}, "secrets": map[string]any{"TOKEN": secretValue},
		"labels": map[string]any{"app": "example"}, "containerLabels": map[string]any{"deployment": fmt.Sprintf("deployment-%d", version)},
		"capabilities": []any{"NET_ADMIN"}, "sysctls": map[string]any{"net.core.somaxconn": "1024"},
		"networks": []any{map[string]any{"name": "example-net", "aliases": []any{"example"},
			"create": map[string]any{"encrypted": true, "subnet": "10.231.0.0/20", "labels": map[string]any{"app": "example"}}}},
		"dns":   map[string]any{"resolver": map[string]any{"service": "dev-dns", "network": "example-net"}},
		"ports": []any{map[string]any{"target": 8080, "published": 18080, "protocol": "tcp", "mode": "host"}},
		"binds": []any{map[string]any{"source": "/etc/ssl/certs", "path": "/etc/ssl/certs", "readOnly": true}},
		"secretFiles": []any{map[string]any{"secret": "example-tls-1-key", "path": "tls.key", "content": secretContent, "mode": 288, "uid": "1000", "gid": "1000",
			"labels": map[string]any{"app": "example"}}},
		"health": map[string]any{"command": "curl -fsS http://localhost:8080/ready || exit 1", "intervalSeconds": 3, "timeoutSeconds": 5, "retries": 3,
			"startPeriodSeconds": 60},
		"update": map[string]any{"order": "start-first", "monitorSeconds": 60}, "stopGraceSeconds": 10, "timeoutSeconds": 180,
		"volatile": map[string]any{"environment": []any{"VERSION"}, "containerLabels": []any{"deployment"}},
	}
}

// manager is laptop as the only manager of a swarm, in which platform is a worker.
type manager struct {
	*docker
	generation int64
	taken      bool           // the service was taken over
	swarm      map[string]any // what it reports of the swarm
}

// newManager has both machines report. docker is laptop with free memory.
func newManager(t *testing.T, d *docker) *manager {
	t.Helper()
	machine := func(id, name, role string) any {
		return map[string]any{"id": id, "hostname": name + ".example.org", "role": role, "state": "ready", "availability": "active", "changedAt": d.Clock.Now().Add(-time.Hour)}
	}
	engine := func(id, role string) map[string]any {
		return map[string]any{"version": "29.1", "swarm": role, "kvm": false, "architecture": "amd64", "swarmNodeId": id}
	}
	m := &manager{docker: d, swarm: map[string]any{"id": swarmID, "managers": 1, "upstreamDns": []any{"192.0.2.53"}, "revision": 0, "unmanaged": []any{}, "services": []any{},
		"abilities": []any{"compare", "existing-secret", "healthy-since", "image-here", "live", "service-directories", "service-logs"},
		"nodes":     []any{machine(laptopInIt, "laptop", "manager"), machine(platformInIt, "platform", "worker")}}}
	d.member = map[string]any{"docker": engine(laptopInIt, "manager"), "volumeNames": []any{"example-data"}, "containerNetworks": []any{}, "taskContainers": []any{}, "swarm": m.swarm}
	d.report(t)
	d.Must(t, "", "PUT", wantedPath, map[string]any{
		"agentVersion": testkit.AgentVersion, "sealingKey": testkit.Key("the sealing key of platform"), "revision": 0, "docker": engine(platformInIt, "worker"),
		"containers": []any{}, "volumes": []any{}, "volumeNames": []any{}, "containerNetworks": []any{}, "taskContainers": []any{}, "swarm": nil,
	}, nil, d.Agent(t, testkit.ID(1), "platform")...)
	return m
}

func (m *manager) request(t *testing.T, version int) {
	t.Helper()
	m.Must(t, testkit.Admin, "PUT", servicesPath+"/"+serviceID, serviceRequest(version), nil)
}

func (m *manager) seedLegacyServiceVolume(t *testing.T, id string) {
	t.Helper()
	m.Exec(t, `UPDATE service SET spec = jsonb_set(spec, '{volumes}', '[{"name":"example-data","path":"/data","readOnly":false}]'::jsonb), volume_names = ARRAY['example-data'] WHERE id = $1`, id)
}

func (m *manager) takeOver(t *testing.T) {
	t.Helper()
	m.Must(t, testkit.Admin, "POST", servicesPath+"/"+serviceID+"/takeover",
		map[string]any{"consumer": "qits-deployments", "swarm": "laptop", "application": application}, nil)
}

// take reads the wanted list, and the next report has carried it out.
func (m *manager) take(t *testing.T) {
	t.Helper()
	var list apigen.WantedList
	m.Must(t, "", "GET", wantedPath, nil, &list, m.headers(t)...)
	m.revision, m.swarm["revision"] = list.Revision, list.Revision
	for _, s := range list.Services {
		m.generation = s.Generation
	}
}

// says has laptop take the wanted list and report the service in a state.
func (m *manager) says(t *testing.T, state string, more map[string]any) {
	t.Helper()
	m.take(t)
	if result, ok := more["result"].(map[string]any); ok {
		result["generation"] = m.generation
	}
	s := map[string]any{"id": serviceID, "name": "dev-example", "consumer": "qits-deployments", "generation": m.generation, "state": state, "problem": nil,
		"image": firstImage, "replicas": 1, "running": 1, "update": nil, "inspectHash": nil, "tasks": []any{}, "result": nil}
	maps.Copy(s, more)
	m.swarm["services"] = []any{s}
	m.report(t)
}

// result is what became of the generation that says is about.
func (m *manager) result(outcome string, more map[string]any) map[string]any {
	out := map[string]any{"outcome": outcome, "kept": false, "reason": nil, "problem": nil, "failedTasks": []any{}, "imageDigest": nil, "at": m.Clock.Now()}
	switch outcome {
	case "pending":
		out["at"] = nil
	case "healthy":
		out["healthySince"], out["imageLocal"] = m.Clock.Now(), false
	}
	maps.Copy(out, more)
	return out
}

// live is what Swarm has of the service, or of one that looks like it.
func (m *manager) live(image string) map[string]any {
	return map[string]any{"labels": map[string]any{"qits.platform.deployments.application": application}, "image": image, "replicas": 1,
		"ports":    []any{map[string]any{"published": 18080, "target": 8080, "protocol": "tcp", "mode": "host"}},
		"networks": []any{map[string]any{"name": "example-net", "address": "10.231.0.7"}}, "dns": []any{"10.231.0.5"}, "updatedAt": m.Clock.Now()}
}

func (m *manager) update(state, message string) map[string]any {
	return map[string]any{"state": state, "startedAt": m.Clock.Now(), "message": message}
}

// task is one on laptop.
func (m *manager) task(id, image, container, state string, more map[string]any) map[string]any {
	deployment := "deployment-1"
	if id == secondTask {
		deployment = "deployment-2"
	}
	out := map[string]any{"id": id, "slot": 1, "nodeId": laptopInIt, "wanted": "running", "state": state, "since": m.Clock.Now(), "error": nil, "exitCode": nil,
		"image": image, "container": container, "deployment": deployment}
	maps.Copy(out, more)
	return out
}

// tasksRun sets the containers of the tasks, as laptop's own agent sees them.
func (m *manager) tasksRun(containers ...any) { m.member["taskContainers"] = containers }

func taskContainer(id, task, state, health string, exitCode any) any {
	return map[string]any{"id": id, "task": task, "state": state, "health": health, "exitCode": exitCode, "outOfMemory": false}
}

// serviceInspect is as the agent sends it: it has blanked the secrets, and every value of a service without a list of them.
func serviceInspect(version int, generation int64, taken bool) (document, hash string) {
	labels := `"app":"example",`
	env, secrets := fmt.Sprintf(`"LOG_LEVEL=info","TOKEN=***","VERSION=%d"`, version), `,"qits.nodes.secrets":"TOKEN"`
	if taken {
		labels, env, secrets = `"qits.platform.deployments.application":"`+application+`",`, `"LOG_LEVEL=***","TOKEN=***"`, ""
	}
	document = fmt.Sprintf(`{"ID":"s3rv1c3k9m3c7r5b8n4d6f0gh","Version":{"Index":42},"Spec":{"Name":"dev-example",`+
		`"Labels":{%s"qits.nodes.consumer":"qits-deployments","qits.nodes.generation":"%d","qits.nodes.id":"%s"%s},`+
		`"TaskTemplate":{"ContainerSpec":{"Image":"registry.example.org/example:%d","Env":[%s]}},"Mode":{"Replicated":{"Replicas":1}}}}`,
		labels, generation, serviceID, secrets, version, env)
	sum := sha256.Sum256([]byte(document))
	return document, hex.EncodeToString(sum[:])
}

// made is says of a service that Swarm has: with its inspect document, in which generation is that of the label. A rollback
// puts the label back too.
func (m *manager) made(t *testing.T, version int, generation int64, state string, more map[string]any) {
	t.Helper()
	document, hash := serviceInspect(version, generation, m.taken)
	image := fmt.Sprintf("registry.example.org/example:%d", version)
	all := map[string]any{"image": image, "inspectHash": hash, "live": m.live(image)}
	maps.Copy(all, more)
	m.says(t, state, all)
	m.Must(t, "", "PUT", "/nodes/api/agent/services/"+serviceID+"/inspect", document, nil, m.headers(t, "Inspect-Hash", hash)...)
}

// runs has the first version run in one healthy task.
func (m *manager) runs(t *testing.T) {
	t.Helper()
	m.tasksRun(taskContainer(firstContainer, firstTask, "running", "healthy", nil))
	m.made(t, 1, 1, "running", map[string]any{
		"tasks":  []any{m.task(firstTask, firstImage, firstContainer, "running", nil)},
		"result": m.result("healthy", map[string]any{"imageDigest": serviceDigest}),
	})
}

const serviceDigest = "registry.example.org/example@sha256:2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"

// compares has laptop answer questions about definitions until the state is left.
func (m *manager) compares(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	m.leave = cancel
	agent, err := m.Nodes.Authenticate(ctx, testkit.Sign(t, "laptop", m.Claims(testkit.ID(2))), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	var answer apigen.ReportedComparison
	if err := json.Unmarshal([]byte(`{"found":true,"replacesTasks":true,"problem":null,"problems":["the secret example-tls-1-key is not there, and the request has no content for it"],
		"changes":[{"field":"environment","name":"VERSION","change":"changed","replacesTasks":false},{"field":"image","name":null,"change":"changed","replacesTasks":true},
		{"field":"health.timeoutSeconds","name":null,"change":"added","replacesTasks":true},{"field":"secrets","name":"OLD_TOKEN","change":"removed","replacesTasks":true}]}`), &answer); err != nil {
		t.Fatal(err)
	}
	go func() {
		tag := ""
		for {
			list, err := m.Nodes.Wanted(ctx, agent, tag, nodes.MaxWait)
			if err != nil {
				return // the state was left
			}
			if list == nil {
				continue
			}
			tag = list.Tag
			for _, q := range list.List.Comparisons {
				if m.Nodes.AnswerComparison(ctx, agent, q.ID, answer) != nil {
					return
				}
			}
		}
	}()
}

// answersServiceLogs has laptop answer questions about service logs while this state lasts.
func (m *manager) answersServiceLogs(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	m.leave = cancel
	agent, err := m.Nodes.Authenticate(ctx, testkit.Sign(t, "laptop", m.Claims(testkit.ID(2))), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	var answer apigen.ReportedServiceLogs
	if err := json.Unmarshal([]byte(`{"tasks":[{"id":"`+firstTask+`","slot":1,"nodeId":"`+laptopInIt+`","state":"running","problem":null}],
		"lines":[{"at":"2026-01-05T08:00:01Z","task":"`+firstTask+`","slot":1,"nodeId":"`+laptopInIt+`","stream":"stdout","text":"listening on :8080"},
		{"at":"2026-01-05T08:00:02Z","task":"`+firstTask+`","slot":1,"nodeId":"`+laptopInIt+`","stream":"stderr","text":"ready"}],"problem":null}`), &answer); err != nil {
		t.Fatal(err)
	}
	go func() {
		tag := ""
		for {
			list, err := m.Nodes.Wanted(ctx, agent, tag, nodes.MaxWait)
			if err != nil {
				return
			}
			if list == nil {
				continue
			}
			tag = list.Tag
			for _, q := range list.List.ServiceLogs {
				if m.Nodes.AnswerServiceLogs(ctx, agent, q.ID, answer) != nil {
					return
				}
			}
		}
	}()
}

// lost has Swarm run a service with a label of ours that nobody requested, as after a lost database.
func (m *manager) lost(t *testing.T, id, name string) {
	t.Helper()
	services, _ := m.swarm["services"].([]any)
	m.swarm["services"] = append(services, map[string]any{"id": id, "name": name, "consumer": "qits-deployments", "generation": 3, "state": "running", "problem": nil,
		"image": firstImage, "replicas": 1, "running": 1, "update": nil, "inspectHash": nil, "tasks": []any{}, "result": nil})
	m.report(t)
}

// serviceStates are the provider states of the services. laptop is docker with free memory in a new network.
func serviceStates(t *testing.T, e *platform, laptop func() *docker) map[string]func() map[string]any {
	params := func(caller string, more ...string) map[string]any {
		out := map[string]any{"service": serviceID, "swarm": "laptop", "node": "laptop"}
		if caller != "" {
			out["authorization"] = caller
		}
		for i := 0; i < len(more); i += 2 {
			out[more[i]] = more[i+1]
		}
		return out
	}
	swarm := func() *manager { return newManager(t, laptop()) }
	healthy := func() *manager {
		m := swarm()
		m.request(t, 1)
		m.runs(t)
		return m
	}
	// second is a healthy service whose second version is requested.
	second := func() *manager {
		m := healthy()
		m.request(t, 2)
		return m
	}
	// unmanaged is a swarm with a service that qits-deployments started by itself.
	unmanaged := func() *manager {
		m := swarm()
		m.swarm["unmanaged"] = []any{map[string]any{"name": "dev-example", "application": application, "image": firstImage, "live": m.live(firstImage)}}
		m.report(t)
		return m
	}
	takenOver := func() *manager {
		m := unmanaged()
		m.takeOver(t)
		m.swarm["unmanaged"], m.taken = []any{}, true
		m.runs(t)
		return m
	}
	// updated is a service whose second version is healthy.
	updated := func() *manager {
		m := second()
		m.tasksRun(taskContainer(secondContainer, secondTask, "running", "healthy", nil))
		m.made(t, 2, 2, "running", map[string]any{
			"update": m.update("completed", "update completed"), "result": m.result("healthy", map[string]any{"imageDigest": serviceDigest}),
			"tasks": []any{m.task(secondTask, secondImage, secondContainer, "running", nil)},
		})
		return m
	}
	const byAdmin = ", asked by an admin"
	const byAgent = "services, asked by the agent of their manager"
	of := func(token string) map[string]any { return map[string]any{"agentToken": token, "service": serviceID} }
	// state is one that an admin asks about, after do.
	state := func(do func()) func() map[string]any {
		return func() map[string]any { do(); return params(admin) }
	}
	// allotted is a service with this memory limit of a service of the project qits, which may use 1 % of the node since then.
	allotted := func(memoryMb any, replicas int) *manager {
		m, body := swarm(), serviceRequest(1)
		body["memoryMb"] = memoryMb
		body["replicas"] = replicas
		m.Must(t, serviceOfQits, "PUT", servicesPath+"/"+serviceID, body, nil)
		if replicas == 0 {
			m.made(t, 1, 1, "stopped", map[string]any{"replicas": 0, "running": 0, "result": m.result("healthy", nil)})
		} else {
			m.runs(t)
		}
		m.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/allotments/qits-workspaces", map[string]any{"percent": 1}, nil)
		m.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/allotments", map[string]any{"state": "on"}, nil)
		return m
	}
	return map[string]func() map[string]any{
		"a swarm without services" + byAdmin: state(func() { swarm() }),
		"a healthy service" + byAdmin:        state(func() { healthy() }),
		"a service that its manager has not heard of" + byAdmin: state(func() {
			swarm().request(t, 1)
		}),
		"a service whose image is being pulled" + byAdmin: state(func() {
			m := swarm()
			m.request(t, 1)
			m.says(t, "pulling", map[string]any{"replicas": 0, "running": 0, "result": m.result("pending", nil)})
		}),
		"a service that is being updated" + byAdmin: state(func() {
			m := second()
			m.tasksRun(taskContainer(firstContainer, firstTask, "running", "healthy", nil), taskContainer(secondContainer, secondTask, "running", "starting", nil))
			m.made(t, 2, 2, "updating", map[string]any{
				"update": m.update("updating", "update in progress"), "result": m.result("pending", nil),
				"tasks": []any{m.task(secondTask, secondImage, secondContainer, "starting", nil), m.task(firstTask, firstImage, firstContainer, "running", nil)},
			})
		}),
		"a service that was updated" + byAdmin: state(func() { updated() }),
		// All its tasks are of the new version. Swarm still watches them, for as long as the definition says.
		"a service that is healthy and still watched" + byAdmin: state(func() {
			m := second()
			m.tasksRun(taskContainer(secondContainer, secondTask, "running", "healthy", nil))
			m.made(t, 2, 2, "updating", map[string]any{
				"update": m.update("updating", "update in progress"), "result": m.result("pending", map[string]any{"healthySince": m.Clock.Now(), "imageLocal": false}),
				"tasks": []any{m.task(secondTask, secondImage, secondContainer, "running", nil)},
			})
		}),
		"a service whose version before was put back" + byAdmin: state(func() {
			m := updated()
			m.Must(t, testkit.Admin, "POST", servicesPath+"/"+serviceID+"/rollback", map[string]any{"deployment": "rollback-1"}, nil)
			m.tasksRun(taskContainer(firstContainer, firstTask, "running", "healthy", nil))
			m.made(t, 1, 3, "running", map[string]any{
				"update": m.update("completed", "update completed"), "result": m.result("healthy", map[string]any{"imageDigest": serviceDigest, "imageLocal": true}),
				"tasks": []any{m.task(firstTask, firstImage, firstContainer, "running", nil)},
			})
		}),
		"a service whose version before does not fit any more" + byAdmin: state(func() {
			updated()
			e.Exec(t, `UPDATE service_version SET spec = jsonb_set(spec, '{environment,LARGE}', to_jsonb(repeat('x', 12 << 20)))`)
		}),
		"a swarm whose manager answers what a definition would change" + byAdmin: state(func() { healthy().compares(t) }),
		"a swarm whose manager does not answer what a definition would change" + byAdmin: state(func() {
			healthy()
			e.now.Store(e.hasty)
		}),
		"a healthy service whose manager answers about logs" + byAdmin: state(func() { healthy().answersServiceLogs(t) }),
		"a healthy service whose manager does not answer about logs" + byAdmin: state(func() {
			healthy()
			e.now.Store(e.hasty)
		}),
		"a healthy service whose manager has an older agent" + byAdmin: state(func() {
			m := healthy()
			delete(m.swarm, "abilities")
			m.report(t)
		}),
		"a swarm whose manager has an older agent" + byAdmin: state(func() {
			m := swarm()
			delete(m.swarm, "abilities")
			m.report(t)
		}),
		"a service whose tasks were kept" + byAdmin: state(func() {
			m := second()
			m.made(t, 2, 2, "running", map[string]any{
				"update": m.update("completed", "update completed"), "result": m.result("healthy", map[string]any{"kept": true, "imageDigest": serviceDigest}),
				"tasks": []any{m.task(firstTask, firstImage, firstContainer, "running", nil)},
			})
		}),
		"a service that was rolled back" + byAdmin: state(func() {
			m := second()
			const failure = "task: non-zero exit (1): dockerexec: unhealthy container"
			m.tasksRun(taskContainer(firstContainer, firstTask, "running", "healthy", nil), taskContainer(secondContainer, secondTask, "exited", "unhealthy", 1))
			m.made(t, 1, 1, "running", map[string]any{
				"update": m.update("rollback_completed", "rollback completed"),
				"tasks": []any{m.task(firstTask, firstImage, firstContainer, "running", nil),
					m.task(secondTask, secondImage, secondContainer, "failed", map[string]any{"wanted": "shutdown", "error": failure, "exitCode": 1})},
				"result": m.result("rolled-back", map[string]any{"reason": "unhealthy", "problem": "a new task did not get healthy: " + failure, "imageDigest": serviceDigest,
					"failedTasks": []any{map[string]any{"id": secondTask, "nodeId": laptopInIt, "state": "failed", "error": failure, "exitCode": 1,
						"log": "reading the configuration\nno database at db:5432, giving up\n"}}}),
			})
		}),
		"a service whose image is missing" + byAdmin: state(func() {
			m := swarm()
			m.request(t, 1)
			const missing = "the registry has no image " + firstImage + ": manifest unknown"
			m.says(t, "gone", map[string]any{"replicas": 0, "running": 0, "problem": missing,
				"result": m.result("failed", map[string]any{"reason": "image-missing", "problem": missing})})
		}),
		"a swarm service past the allotment, asked by a service of the project qits": func() map[string]any { allotted(256, 0); return params(service) },
		"a swarm service past the allotment whose manager answers what a definition would change, asked by a service of the project qits": func() map[string]any {
			allotted(256, 0).compares(t)
			return params(service)
		},
		"a swarm service without a memory limit where the allotments apply, asked by a service of the project qits": func() map[string]any { allotted(nil, 1); return params(service) },
		"a stopped service" + byAdmin: state(func() {
			m := healthy()
			m.Must(t, testkit.Admin, "PUT", servicesPath+"/"+serviceID+"/replicas", map[string]any{"replicas": 0, "deployment": "stop-1"}, nil)
			m.tasksRun()
			m.made(t, 1, 2, "stopped", map[string]any{"replicas": 0, "running": 0, "result": m.result("healthy", nil)})
		}),
		"a service that was removed" + byAdmin: state(func() {
			healthy().Must(t, testkit.Admin, "DELETE", servicesPath+"/"+serviceID, nil, nil)
		}),
		"a service that was handed back" + byAdmin: state(func() {
			takenOver().Must(t, testkit.Admin, "POST", servicesPath+"/"+serviceID+"/handback", nil, nil)
		}),
		"a service that nobody has taken over" + byAdmin: state(func() { unmanaged() }),
		"a service that is being taken over" + byAdmin:   state(func() { unmanaged().takeOver(t) }),
		"a service that was taken over" + byAdmin:        state(func() { takenOver() }),
		"a service whose takeover failed" + byAdmin: state(func() {
			m := swarm()
			m.takeOver(t)
			const none = "no service has the label qits.platform.deployments.application with the value " + application
			m.says(t, "gone", map[string]any{"name": "", "image": "", "replicas": 0, "running": 0, "problem": none,
				"result": m.result("failed", map[string]any{"reason": "not-found", "problem": none})})
		}),
		"a service whose name another one has" + byAdmin: func() map[string]any {
			healthy()
			return params(admin, "service", otherServiceID)
		},
		"a service whose directory another one mounts" + byAdmin: func() map[string]any {
			m := swarm()
			req := serviceRequest(1)
			req["project"] = "qits"
			req["component"] = "example"
			req["directories"] = []any{map[string]any{"name": "data", "path": "/srv-data"}}
			m.Must(t, testkit.Admin, "PUT", servicesPath+"/"+serviceID, req, nil)
			return params(admin, "service", otherServiceID)
		},
		"a swarm without services, asked by a service of the project qits for a directory of another project": func() map[string]any {
			swarm()
			return params(service)
		},
		"a healthy service in a swarm that is away" + byAdmin: state(func() { e.twoMinutesAgo(func() { healthy() }) }),
		"a swarm whose manager has no key for secrets" + byAdmin: state(func() {
			swarm()
			e.Exec(t, "UPDATE docker_agent SET sealing_key = NULL")
		}),
		"a swarm with as many services as there can be" + byAdmin: func() map[string]any {
			healthy()
			e.Exec(t, `UPDATE service SET spec = jsonb_set(spec, '{environment,LARGE}', to_jsonb(repeat('x', 12 << 20)))`)
			return params(admin, "service", otherServiceID)
		},
		"a service that nobody requested" + byAdmin: func() map[string]any {
			swarm().lost(t, serviceID, "dev-example")
			return params(admin, "orphan", serviceID)
		},
		"no such service" + byAdmin:                     func() map[string]any { swarm(); return params(admin, "node", "nowhere") },
		"no such swarm" + byAdmin:                       func() map[string]any { laptop(); return params(admin) },
		"services, asked by an admin with wrong values": state(func() { healthy() }),
		"services, asked without a sign-in":             func() map[string]any { healthy(); return params("") },
		"services, asked by somebody without a role":    func() map[string]any { healthy(); return params(nobody) },

		// The second process of the agent. Its list has one of everything, so that a consumer can bind all its fields.
		byAgent: func() map[string]any {
			m := swarm()
			m.request(t, 1)
			m.seedLegacyServiceVolume(t, serviceID)
			m.says(t, "updating", map[string]any{"running": 0, "result": m.result("pending", nil)})
			m.lost(t, otherServiceID, "dev-lost")
			m.Must(t, testkit.Admin, "DELETE", "/nodes/api/orphans/laptop/service/"+otherServiceID, nil, nil)
			return of(agent)
		},
		"a question about a definition, asked by the agent of the manager": func() map[string]any {
			m := swarm()
			m.request(t, 1)
			m.seedLegacyServiceVolume(t, serviceID)
			m.take(t)
			// The question is the definition that the service has, with the box of its secrets: that is what a list has of both.
			e.Exec(t, `INSERT INTO service_question (id, node_id, service, asked_at) SELECT $1, x.node_id, jsonb_build_object('id', s.id, 'generation', 1, 'operation', 'deploy',
				'wanted', 'running', 'consumer', s.consumer, 'name', s.name, 'application', null, 'replicas', 1, 'settled', false, 'begun', false, 'recreate', false,
				'dataNodes', jsonb_build_array($3::text), 'definition', s.spec, 'secretNames', to_jsonb(s.secret_names),
				'sealed', replace(encode(x.sealed, 'base64'), E'\\n', ''), 'sealedFor', x.sealed_for), $4
				FROM service s JOIN service_secret x ON x.service_id = s.id WHERE x.node_id = $2`, questionID, testkit.ID(2), laptopInIt, e.Clock.Now())
			e.Exec(t, "DELETE FROM service")
			out := of(agent)
			out["question"] = questionID
			return out
		},
		"a question about service logs, asked by the agent of the manager": func() map[string]any {
			m := healthy()
			m.seedLegacyServiceVolume(t, serviceID)
			m.take(t)
			e.Exec(t, `INSERT INTO service_log_question (id, service_id, node_id, task_id, lines, asked_at) VALUES ($1, $2, $3, $4, 200, $5)`,
				questionID, serviceID, testkit.ID(2), firstTask, e.Clock.Now())
			out := of(agent)
			out["question"] = questionID
			return out
		},
		byAgent + " with wrong values":                  func() map[string]any { healthy(); return of(agent) },
		byAgent + " whose clock is ten minutes slow":    func() map[string]any { healthy(); return of(agentWrongClock) },
		"no such service, asked by the agent of a node": func() map[string]any { swarm(); return of(agent) },
		byAgent + " with a token that was used": func() map[string]any {
			token := healthy().headers(t)
			e.Must(t, "", "GET", wantedPath, nil, nil, token...)
			e.usedToken.Store(token[1])
			return of(agentUsedToken)
		},
		"services of a node that was removed, asked by its agent": func() map[string]any {
			healthy()
			e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
			return of(agent)
		},
		"services, asked too often by the agent of their manager": func() map[string]any {
			healthy()
			e.now.Store(e.busy)
			return of(agent)
		},
	}
}
