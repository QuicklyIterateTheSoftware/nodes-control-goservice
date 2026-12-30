package services

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// registry is one of two images, example:1 and example:2, whose only file is a program that is /bin/sh: each health check succeeds, and without -c it waits.
type registry struct {
	server *http.Server
	parts  map[string][]byte // by the digest
	tags   map[string]string
}

const manifestType = "application/vnd.docker.distribution.manifest.v2+json"

func digestOf(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

func newRegistry(t *testing.T, program []byte) *registry {
	t.Helper()
	r := &registry{parts: map[string][]byte{}, tags: map[string]string{}}
	var plain, zipped bytes.Buffer
	files := tar.NewWriter(&plain)
	_ = files.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "bin/", Mode: 0o755})
	_ = files.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "bin/sh", Mode: 0o755, Size: int64(len(program))})
	_, _ = files.Write(program)
	_ = files.Close()
	z := gzip.NewWriter(&zipped)
	_, _ = z.Write(plain.Bytes())
	_ = z.Close()
	layer := digestOf(zipped.Bytes())
	r.parts[layer] = zipped.Bytes()
	for _, tag := range []string{"1", "2"} {
		config, _ := json.Marshal(map[string]any{"architecture": "amd64", "os": "linux", "config": map[string]any{"Cmd": []string{"/bin/sh"}, "Env": []string{"VERSION_OF_IMAGE=" + tag}},
			"rootfs": map[string]any{"type": "layers", "diff_ids": []string{digestOf(plain.Bytes())}}})
		r.parts[digestOf(config)] = config
		manifest, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": manifestType,
			"config": map[string]any{"mediaType": "application/vnd.docker.container.image.v1+json", "size": len(config), "digest": digestOf(config)},
			"layers": []any{map[string]any{"mediaType": "application/vnd.docker.image.rootfs.diff.tar.gzip", "size": zipped.Len(), "digest": layer}}})
		r.parts[digestOf(manifest)], r.tags[tag] = manifest, digestOf(manifest)
	}
	r.server = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/v2/" {
			return
		}
		name := filepath.Base(q.URL.Path)
		if d := r.tags[name]; d != "" {
			name = d
		}
		part, ok := r.parts[name]
		if !ok {
			http.NotFound(w, q)
			return
		}
		if strings.Contains(q.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", manifestType)
		}
		w.Header().Set("Docker-Content-Digest", name)
		http.ServeContent(w, q, "", time.Time{}, bytes.NewReader(part))
	})}
	l, err := net.Listen("tcp", "127.0.0.1:5000") // Docker speaks HTTP with this address
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = r.server.Serve(l) }()
	t.Cleanup(func() { _ = r.server.Close() })
	return r
}

// realSwarm is the Docker of the virtual machine, a manager without any service, with the registry that it pulls from. Without one the test is skipped. NODES_REAL_SWARM is the program for the
// images.
func realSwarm(t *testing.T) (*registry, *engine.Client, engine.Info) {
	t.Helper()
	path := os.Getenv("NODES_REAL_SWARM")
	if path == "" {
		t.Skip("NODES_REAL_SWARM is not set: see docs/trials/swarm-trial.sh")
	}
	program, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c := engine.New(dockerSocket)
	info, err := c.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if there, err := c.Services(t.Context()); err != nil || len(there) > 0 {
		t.Fatalf("this is no swarm for trials: %d services, %v", len(there), err)
	}
	return newRegistry(t, program), c, info
}

// runsFor lets a loop work on the real Docker until stop is called, with a control service that answers all the time.
func (w *world) runsFor(ctx context.Context, l *Loop) (stop func()) {
	w.l = l
	run, cancel := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() { defer close(ended); _ = l.Run(run) }()
	go func() {
		for run.Err() == nil {
			w.contact()
			time.Sleep(time.Second)
		}
	}()
	return func() { cancel(); <-ended }
}

// TestARealSwarmRollsBack finds a running task of the old version at each `rolled-back`, and `failed` when the old version cannot start again. docs/trials/swarm-trial.sh runs it in a virtual
// machine, as the one below. That Swarm completes its rollback too early is a race: the log says how often it did.
func TestARealSwarmRollsBack(t *testing.T) {
	_, c, info := realSwarm(t)
	ctx := t.Context()
	w := &world{t: t, d: &enginetest.Engine{Socket: dockerSocket}, dir: filepath.Join(t.TempDir(), "state"), secrets: map[string]containers.ServiceSecrets{}, want: map[string]control.WantedService{},
		patience: 5 * time.Minute}
	defer w.runsFor(ctx, newLoop(w, Options{Docker: c, Servers: func() []string { return []string{"192.0.2.53"} }}))()
	w.tell()
	w.until("the loop knows the swarm", func() bool { w.l.mu.Lock(); defer w.l.mu.Unlock(); return w.l.facts.swarm != "" && w.l.notes != nil })

	// old are the tasks of the old version that Swarm wants, and since when all of them run: nil while one does not.
	old := func(s engine.Service, replicas int) (all []engine.Task, since *time.Time, err error) {
		list, err := c.Tasks(ctx, s.ID)
		if err != nil {
			return nil, nil, err
		}
		n, last := 0, time.Time{}
		for _, one := range list {
			if !wanted(one) || strings.Contains(string(one.Spec), "FAIL=") {
				continue
			}
			all = append(all, one)
			if one.State == engine.TaskRunning {
				n++
			}
			if one.At.After(last) {
				last = one.At
			}
		}
		if n < replicas || n < len(all) {
			return all, nil, nil
		}
		return all, &last, nil
	}
	// watch reports whether Swarm said that its rollback is completed while the old version did not run.
	watch := func(name string, replicas int) (early func() bool) {
		run, cancel := context.WithCancel(ctx)
		began := time.Now() // else it could be the rollback of the round before
		found := make(chan bool, 1)
		go func() {
			is := false
			for run.Err() == nil && !is {
				if s, err := c.Service(run, name); err == nil && s.Update != nil && s.Update.State == engine.UpdateRollbackCompleted && s.Update.StartedAt.After(began) {
					_, since, err := old(s, replicas)
					is = err == nil && since == nil
				}
				time.Sleep(50 * time.Millisecond)
			}
			found <- is
		}()
		return func() bool { cancel(); return <-found }
	}
	fails := func(_ *control.WantedService, d *control.ServiceDefinition) {
		d.Environment["FAIL"], d.Binds = "yes", nil
	}
	first := func(id string, replicas int) control.WantedService {
		s := of(id, 1, "127.0.0.1:5000/example:1")
		s.Replicas, s.Definition.Replicas, s.Definition.Swarm, s.Definition.Update.Order = &replicas, replicas, info.Swarm.Cluster.ID, engine.StopFirst
		return s
	}

	early, rounds := 0, 0
	for _, replicas := range []int{1, 3} {
		id := map[int]string{1: one, 3: two}[replicas]
		w.runs(first(id, replicas))
		name := w.want[id].Name
		for range map[int]int{1: 6, 3: 2}[replicas] {
			was := watch(name, replicas)
			w.next(id, control.OperationDeploy, fails)
			generation := w.want[id].Generation
			r := w.gets(id, control.OutcomeRolledBack, generation)
			s, err := c.Service(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			tasks, since, err := old(s, replicas)
			if err != nil || since == nil || r.At == nil || r.At.Sub(*since) < 5*time.Second {
				t.Errorf("%s, generation %d is rolled back at %v, and the old version runs since %v: %v, %v", name, generation, r.At, since, tasks, err)
			}
			rounds++
			hasty := was()
			if hasty {
				early++
			}
			t.Logf("%s, generation %d: rolled back at %s, Swarm says %s, too early %v: %s", name, generation, r.At, s.Update.State, hasty, text(r.Problem))
			w.settled(id)
		}
	}
	t.Logf("%d rollbacks, and Swarm completed %d of them while the old version did not run", rounds, early)

	// An old version that cannot start again, as its directory is gone.
	const third = "11111111-0000-4000-8000-000000000003"
	needed := filepath.Join(t.TempDir(), "needed")
	if err := os.Mkdir(needed, 0o755); err != nil {
		t.Fatal(err)
	}
	s := first(third, 1)
	s.Name, s.Definition.Name, s.Definition.TimeoutSeconds = "dev-three", "dev-three", 60
	s.Definition.Binds = []control.ServiceBind{{Source: needed, Path: "/needed"}}
	w.runs(s)
	if err := os.Rename(needed, needed+"-away"); err != nil {
		t.Fatal(err)
	}
	begun := time.Now()
	w.next(third, control.OperationDeploy, fails)
	r := w.gets(third, control.OutcomeFailed, 2)
	took := time.Since(begun)
	if !strings.Contains(text(r.Problem), "the old version did not come back either") || !strings.Contains(text(r.Problem), "bind source path does not exist") || took > 3*time.Minute {
		t.Errorf("after %s: %s", took, w.show())
	}
	t.Logf("the old version stays down, after %s: %s", took, text(r.Problem))
}

// TestARealSwarmKeepsTheTasks is TestAServiceOfQitsDeploymentsKeepsItsTasks with the Swarm of a real Docker. docs/trials/swarm-trial.sh runs it in a virtual machine; it makes and
// removes services, so it is for nothing else.
func TestARealSwarmKeepsTheTasks(t *testing.T) {
	r, c, info := realSwarm(t)
	ctx := t.Context()
	all := deployed(t)
	group, ok := groupOf(dockerSocket)()
	if !ok {
		t.Fatal("the socket of Docker has no group")
	}
	real := map[string]string{`"Groups": ["998"]`: fmt.Sprintf(`"Groups": ["%d"]`, group)}
	for _, name := range []string{"qits-net", "qits-private"} {
		if _, err := c.CreateNetwork(ctx, engine.NetworkSpec{Name: name, Driver: "overlay", Attachable: true}); err != nil {
			t.Fatal(err)
		}
		n, err := c.Network(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		real["NETWORK-"+name] = n.ID
	}
	for _, name := range []string{"qits-tls-a1b-crt", "qits-tls-a1b-key"} {
		id, err := c.CreateSecret(ctx, name, nil, []byte("not-a-real-key"))
		if err != nil {
			t.Fatal(err)
		}
		real["SECRET-"+name] = id
	}
	patiently := func(what string, is func() bool) {
		t.Helper()
		for end := time.Now().Add(2 * time.Minute); !is(); time.Sleep(500 * time.Millisecond) {
			if time.Now().After(end) {
				all, _ := c.Tasks(ctx)
				for _, one := range all {
					t.Logf("task %s of %s: wanted %s, is %s, %s %s", one.ID, one.ServiceID, one.DesiredState, one.State, one.Message, one.Err)
				}
				t.Fatalf("not so: %s", what)
			}
		}
	}
	// tasks are those that Swarm wants, and how many there ever were.
	tasks := func(name string) (now []string, ever int, running bool) {
		s, err := c.Service(ctx, name)
		if err != nil {
			return nil, 0, false
		}
		list, err := c.Tasks(ctx, s.ID)
		if err != nil {
			return nil, 0, false
		}
		running = s.Update == nil || s.Update.State == "completed"
		for _, one := range list {
			if one.DesiredState == "running" {
				now = append(now, one.ID+" "+one.ContainerID)
				running = running && one.State == "running"
			}
		}
		return now, len(list), running && len(now) == 1
	}
	runs := func(name string) { patiently(name+" runs", func() bool { _, _, ok := tasks(name); return ok }) }
	filled := func(raw json.RawMessage) engine.ServiceDocument {
		text := string(raw)
		for from, to := range real {
			text = strings.ReplaceAll(text, from, to)
		}
		text = strings.ReplaceAll(text, "registry.example.org/example@sha256:2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", "127.0.0.1:5000/example@"+r.tags["1"])
		return engine.ServiceDocument(strings.ReplaceAll(text, "registry.example.org/example:1", "127.0.0.1:5000/example:1"))
	}
	create := func(doc engine.ServiceDocument) {
		t.Helper()
		if _, _, err := c.CreateService(ctx, doc, nil); err != nil {
			t.Fatalf("%s: %v", doc.Name(), err)
		}
	}

	// The DNS service is there first, as its address is in the others.
	resolver := strings.ReplaceAll(string(all["private"]), "example-private", strings.TrimPrefix(resolverName, "dev-"))
	create(filled(json.RawMessage(strings.ReplaceAll(resolver, "10.231.0.5", "192.0.2.54"))))
	runs(resolverName)
	s, err := c.Service(ctx, resolverName)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(s.VirtualIPs, func(v engine.VirtualIP) bool { return v.NetworkID == real["NETWORK-qits-private"] })
	if i < 0 {
		t.Fatalf("%+v", s.VirtualIPs)
	}
	real["10.231.0.5"] = s.VirtualIPs[i].Addr.Addr().String()

	for round, updated := range []bool{false, true} {
		kinds := slices.DeleteFunc(slices.Sorted(maps.Keys(all)), func(kind string) bool { return strings.HasSuffix(kind, "-updated") != updated })
		t.Run([]string{"created", "updated"}[round], func(t *testing.T) {
			w := &world{t: t, d: &enginetest.Engine{Socket: dockerSocket}, dir: filepath.Join(t.TempDir(), "state"), secrets: map[string]containers.ServiceSecrets{}, want: map[string]control.WantedService{},
				patience: 2 * time.Minute}
			docs, noTask, before, number, id := map[string]engine.ServiceDocument{}, map[string]bool{}, map[string][]string{}, map[string]int{}, map[string]string{}
			for i, kind := range kinds {
				docs[kind], id[kind] = filled(all[kind]), fmt.Sprintf("11111111-0000-4000-8000-%012d", i+1)
				first := docs[kind]
				if updated {
					first = filled(all[strings.TrimSuffix(kind, "-updated")])
					// Swarm never starts a second task beside one with the same port of the node, so this one has its first task with the second version.
					if strings.Contains(string(first), `"PublishMode": "host"`) && strings.Contains(string(docs[kind]), `"Order": "start-first"`) {
						first, noTask[kind] = engine.ServiceDocument(strings.Replace(string(first), `"Replicas": 1`, `"Replicas": 0`, 1)), true
					}
				}
				create(first)
			}
			for _, kind := range kinds {
				name := docs[kind].Name()
				if !noTask[kind] {
					runs(name)
				}
				if updated {
					was, _, _ := tasks(name)
					s, err := c.Service(ctx, name)
					if err == nil {
						_, err = c.UpdateService(ctx, s.ID, s.Version, docs[kind], nil)
					}
					if err != nil {
						t.Fatalf("%s: %v", kind, err)
					}
					patiently(name+" has its second version", func() bool { now, _, ok := tasks(name); return ok && !slices.Equal(now, was) })
				}
			}
			for _, kind := range kinds {
				before[kind], number[kind], _ = tasks(docs[kind].Name())
			}
			same := func(kind, after string) {
				t.Helper()
				if now, ever, ok := tasks(docs[kind].Name()); !ok || !slices.Equal(now, before[kind]) || ever != number[kind] {
					t.Errorf("%s: %s the tasks are %q of %d, not %q of %d", kind, after, now, ever, before[kind], number[kind])
				}
			}

			l := newLoop(w, Options{Docker: c, Servers: func() []string { return []string{"192.0.2.53"} }})
			stop := w.runsFor(ctx, l)
			defer stop()
			asks := map[string]control.WantedService{}
			for _, kind := range kinds {
				d, secrets := w.asked(docs[kind])
				d.Swarm = info.Swarm.Cluster.ID
				asks[kind] = control.WantedService{ID: id[kind], Generation: 2, Operation: control.OperationDeploy, Wanted: control.WantedRunning, Consumer: d.Consumer, Name: d.Name, Replicas: &d.Replicas,
					Definition: &d, SecretNames: slices.Sorted(maps.Keys(secrets)), Sealed: some("a box"), SealedFor: some("this node")}
				w.mu.Lock()
				w.secrets[id[kind]] = containers.ServiceSecrets{Secrets: containers.Secrets{Values: secrets}}
				w.mu.Unlock()
			}
			compared := func(kind, when string) control.ServiceComparison {
				t.Helper()
				out := l.Compare(ctx, control.ServiceQuestion{ID: "q", Service: asks[kind]})
				if out.Problem != nil || !out.Found || out.ReplacesTasks || !onlyThePort(*asks[kind].Definition, out.Problems) {
					t.Errorf("%s, %s: %q, replaces %v, problem %q, problems %q", kind, when, said(out), out.ReplacesTasks, text(out.Problem), out.Problems)
				}
				return out
			}
			w.tell()
			w.until("the loop knows the swarm", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.facts.swarm != "" && l.notes != nil })
			for _, kind := range kinds {
				compared(kind, "before the takeover")
				w.want[id[kind]] = control.WantedService{ID: id[kind], Generation: 1, Operation: control.OperationTakeover, Wanted: control.WantedRunning, Consumer: "qits-deployments",
					Application: docs[kind].Labels()[labelApplication]}
			}
			w.tell()
			all := func(generation int64, after string, kept bool) {
				t.Helper()
				for _, kind := range kinds {
					if r := w.gets(id[kind], control.OutcomeHealthy, generation); r.Kept != kept {
						t.Errorf("%s: %+v", kind, r)
					}
					w.settled(id[kind])
				}
				time.Sleep(15 * time.Second) // Swarm would have begun by then
				for _, kind := range kinds {
					same(kind, after)
				}
			}
			kept := w.report(id[kinds[0]]).Result
			w.until("the first takeover is decided", func() bool {
				kept = w.report(id[kinds[0]]).Result
				return kept != nil && kept.Outcome != control.OutcomePending
			})
			all(1, "after the takeover", kept.Kept)

			for _, kind := range kinds {
				compared(kind, "after the takeover")
				w.want[id[kind]] = asks[kind]
			}
			w.tell()
			all(2, "after the same definition", true)
			for _, kind := range kinds {
				if out := compared(kind, "after the same definition"); len(out.Changes) > 0 {
					t.Errorf("%s has the definition now: %q", kind, said(out))
				}
				w.next(id[kind], control.OperationDeploy, func(_ *control.WantedService, d *control.ServiceDefinition) {
					d.Labels[deploymentLabel], d.ContainerLabels[deploymentLabel] = "another", "another"
					d.Environment["OTEL_RESOURCE_ATTRIBUTES"], d.Environment["QUARKUS_OTEL_RESOURCE_ATTRIBUTES"] = "service.version=3", "service.version=3"
				})
			}
			all(3, "after the next deployment of the same content", true)
			t.Logf("kept their tasks: %q", kinds)

			// Another image, that is here, while the registry is away: this one does replace the task, and it is healthy before Swarm has watched it for 30 s.
			if updated {
				if err := c.Pull(ctx, "127.0.0.1:5000/example:2", nil, nil); err != nil {
					t.Fatal(err)
				}
				_ = r.server.Close()
				kind := kinds[0]
				w.next(id[kind], control.OperationDeploy, func(_ *control.WantedService, d *control.ServiceDefinition) { d.Image = "127.0.0.1:5000/example:2" })
				w.until("it is healthy and still watched", func() bool {
					r := w.report(id[kind]).Result
					return r != nil && r.Generation == 4 && r.Outcome == control.OutcomePending && r.HealthySince != nil
				})
				got := w.gets(id[kind], control.OutcomeHealthy, 4)
				if now, _, _ := tasks(docs[kind].Name()); got.Kept || got.ImageLocal == nil || !*got.ImageLocal || slices.Equal(now, before[kind]) {
					t.Errorf("another image: %+v, tasks %q", got, now)
				}
				t.Logf("another image without its registry: healthy since %s, decided %s", got.HealthySince, time.Now().UTC())
			}
			w.quiet("resource-password", "setting-token")
			stop()
			for _, kind := range kinds {
				s, err := c.Service(ctx, docs[kind].Name())
				if err == nil {
					err = c.RemoveService(ctx, s.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			patiently("their containers are gone", func() bool {
				list, err := c.Containers(ctx)
				n := 0
				for _, one := range list {
					if one.State == "running" {
						n++
					}
				}
				return err == nil && n == 1
			})
		})
	}
}
