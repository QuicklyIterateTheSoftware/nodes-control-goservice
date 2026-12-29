package endtoend

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const week = 7 * 24 * time.Hour

func TestTheLifeOfAContainer(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	alpha, beta := w.join("alpha", 4000), w.join("beta", 6000)
	for _, image := range []string{"registry.example.org/app:1", "registry.example.org/app:2"} {
		beta.d.Publish(image, enginetest.Image{Login: &enginetest.Login{Username: "somebody", Password: password}})
	}
	release := beta.d.HoldPull("registry.example.org/app:1")
	body := request("registry.example.org/app:1", 2000, withVolume, withSecrets)
	c := w.put(201, one, body)
	if c.Node.Target != "beta" || c.Generation != 1 || !slices.Equal(c.SecretNames, []string{"TOKEN"}) || len(c.Volumes) != 1 || !c.Volumes[0].Mounted {
		t.Fatalf("%+v", c)
	}
	volume := c.Volumes[0]
	w.until("the pull is shown", func() bool { c = w.view(one); return c.State == "pulling" && c.Pull != nil && c.Pull.Layers == 2 })
	if beta.of(one).ID != "" {
		t.Error("there is a container before its image")
	}
	release()
	c = w.reaches(one, "running", 1)
	if c.StartedAt == nil || c.ReportedAt == nil || c.ExitCode != nil || c.Problem != nil {
		t.Errorf("%+v", c)
	}

	// In Docker it is what was asked for, with the secret.
	first := beta.of(one)
	env := first.Config.Env
	if !slices.Contains(env, "TOKEN="+token) || !slices.Contains(env, "LEVEL=info") || first.Config.HostConfig.Memory != 2000*mebi || first.Config.HostConfig.MemorySwap != 2000*mebi {
		t.Errorf("%+v", first.Config)
	}
	if v, ok := beta.volume(volume.DockerName); !ok || v.Labels["qits.nodes.id"] != volume.ID || v.Containers != 1 {
		t.Errorf("%+v", v)
	}
	if len(alpha.d.Containers()) != 0 {
		t.Error("alpha has it too")
	}
	beta.d.SetVolume(volume.DockerName, 4711)
	kept := func() {
		t.Helper()
		if v, _ := beta.volume(volume.DockerName); v.Bytes != 4711 || v.Labels["qits.nodes.id"] != volume.ID {
			t.Errorf("it is another volume: %+v", v)
		}
		if now := w.view(one).Volumes; !slices.Equal(now, c.Volumes) {
			t.Errorf("%+v", now)
		}
	}

	// The inspect document is there, without the secret.
	w.until("the inspect document is there", func() bool { c = w.view(one); return c.Inspect != nil })
	if i := c.Inspect; i.ID != first.ID || !slices.Contains(i.Config.Env, "TOKEN=***") || !slices.Contains(i.Config.Env, "LEVEL=info") ||
		len(i.Mounts) != 1 || i.Mounts[0].Name != volume.DockerName || i.Mounts[0].Destination != "/work" {
		t.Errorf("%+v", i)
	}

	w.logsInPages(beta, one)

	// Another limit, for the same run.
	w.ask(200, "PUT", containersPath+"/"+one+"/memory", map[string]any{"memoryMb": 3000}, &c)
	if c.MemoryMb != 3000 || c.Generation != 1 {
		t.Errorf("%+v", c)
	}
	w.until("Docker has the new limit", func() bool { return beta.of(one).Config.HostConfig.Memory == 3000*mebi })
	w.until("the inspect document has it", func() bool { return w.view(one).Inspect.HostConfig.Memory == 3000*mebi })
	beta.same(first)
	w.put(200, one, body) // the old number is still the same request
	if c = w.view(one); c.Generation != 1 || c.MemoryMb != 3000 {
		t.Errorf("%+v", c)
	}

	if c = w.post(one, "stop"); c.Wanted != "stopped" {
		t.Errorf("%+v", c)
	}
	c = w.reaches(one, "stopped", 1)
	if now := beta.of(one); now.ID != first.ID || now.State.Running || c.FinishedAt == nil {
		t.Errorf("%+v %+v", now, c)
	}
	kept()

	if c = w.post(one, "start"); c.Wanted != "running" || c.Generation != 2 {
		t.Errorf("%+v", c)
	}
	c = w.reaches(one, "running", 2)
	second := beta.of(one)
	if second.ID == first.ID || !slices.Contains(second.Config.Env, "TOKEN="+token) || second.Config.HostConfig.Memory != 3000*mebi {
		t.Errorf("%+v", second)
	}
	kept()

	// A new generation: the old one runs on during the pull.
	release = beta.d.HoldPull("registry.example.org/app:2")
	if c = w.put(200, one, request("registry.example.org/app:2", 2000, withVolume, withSecrets)); c.Generation != 3 {
		t.Errorf("%+v", c)
	}
	w.reaches(one, "pulling", 3)
	beta.same(second)
	release()
	c = w.reaches(one, "running", 3)
	third := beta.of(one)
	if third.ID == second.ID || third.Config.Image != "registry.example.org/app:2" || third.Config.HostConfig.Memory != 2000*mebi {
		t.Errorf("%+v", third)
	}
	w.until("the inspect document is of the new one", func() bool { i := w.view(one).Inspect; return i != nil && i.ID == third.ID })
	kept()
	if len(w.orphans()) != 0 {
		t.Errorf("%+v", w.orphans())
	}
}

// logsInPages reads five lines two by two, and then what comes later.
func (w *world) logsInPages(n *node, id string) {
	w.t.Helper()
	type page struct {
		Lines      []struct{ Stream, Text string }
		NextCursor *string
		Problem    *string
	}
	name := n.of(id).Name
	n.d.Log(name, "stdout", "1", "2", "3")
	n.d.Log(name, "stderr", "4", "5")
	cursor := ""
	read := func() (texts string) {
		w.t.Helper()
		path := containersPath + "/" + id + "/logs?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		var p page
		w.ask(200, "GET", path, nil, &p)
		if p.Problem != nil {
			w.t.Errorf("a page has the problem %s", *p.Problem)
		}
		if p.NextCursor != nil {
			cursor = *p.NextCursor
		}
		for _, l := range p.Lines {
			texts += l.Text + map[string]string{"stdout": "o", "stderr": "e"}[l.Stream] + " "
		}
		return texts
	}
	for i, want := range []string{"1o 2o ", "3o 4e ", "5e ", ""} {
		if got := read(); got != want {
			w.t.Errorf("page %d: %q, want %q", i+1, got, want)
		}
	}
	n.d.Log(name, "stdout", "6")
	if got := read(); got != "6o " {
		w.t.Errorf("the page after the end: %q", got)
	}
}

func TestNoSpace(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 1000)
	alpha.d.Load("app:1", enginetest.Image{})
	w.put(201, one, request("app:1", 700))
	w.reaches(one, "running", 1)
	body := request("app:1", 600, withVolume, withSecrets)
	asked := time.Now()
	w.refused(409, "no-space", "PUT", containersPath+"/"+two, body)
	if took := time.Since(asked); took > 5*time.Second {
		t.Errorf("the answer took %v", took)
	}
	var all []container
	w.ask(200, "GET", containersPath, nil, &all)
	if len(all) != 1 || all[0].ID != one || !w.unknown(two) || len(w.orphans()) != 0 {
		t.Errorf("something of the refused one is kept: %+v", all)
	}
	var c container
	w.ask(202, "DELETE", containersPath+"/"+one, nil, &c)
	if c.State != "ending" || c.Wanted != "ended" {
		t.Errorf("%+v", c)
	}
	w.until("the first one is gone", func() bool { return w.unknown(one) })
	if left := alpha.d.Containers(); len(left) != 0 || len(alpha.d.VolumeNames()) != 0 {
		t.Errorf("%+v, volumes %q", left, alpha.d.VolumeNames())
	}
	if c = w.put(201, two, body); c.Generation != 1 {
		t.Errorf("%+v", c)
	}
	w.reaches(two, "running", 1)
}

func TestGivingUp(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 4000)
	alpha.d.Load("app:1", enginetest.Image{})
	body := request("app:1", 500, withVolume)
	volume := w.put(201, one, body).Volumes[0]
	other := w.put(201, two, body).Volumes[0]
	w.reaches(one, "running", 1)
	w.reaches(two, "running", 1)
	stranger := alpha.foreign("stranger", nil)
	alpha.foreign("unknown", map[string]string{"qits.nodes.id": three})

	given := w.now()
	w.ask(202, "DELETE", containersPath+"/"+one, nil, nil)
	w.until("it is gone", func() bool { return w.unknown(one) })
	if alpha.of(one).ID != "" {
		t.Error("it is still in Docker")
	}
	find := func(id string) orphan {
		all := w.orphans()
		if i := slices.IndexFunc(all, func(o orphan) bool { return o.ID == id }); i >= 0 {
			return all[i]
		}
		return orphan{}
	}
	check := func() {
		t.Helper()
		o := find(volume.ID)
		if o.Kind != "volume" || o.Name != "work" || o.State != "kept" || o.Node.Target != "alpha" || o.DeleteAt == nil || o.DeleteAt.Sub(given.Add(week)).Abs() > time.Minute {
			t.Errorf("%+v", o)
		}
		if _, ok := alpha.volume(volume.DockerName); !ok {
			t.Error("the volume is not in Docker any more")
		}
	}
	check()
	w.refused(409, "ended", "PUT", containersPath+"/"+one, body)
	w.until("the unknown container is an orphan", func() bool {
		o := find(three)
		return o.Kind == "container" && o.State == "running" && o.DeleteAt == nil
	})

	w.later(week - time.Hour)
	w.cleanUp()
	check()
	w.later(2 * time.Hour)
	w.cleanUp()
	w.until("the volume is gone", func() bool { _, ok := alpha.volume(volume.DockerName); return !ok && find(volume.ID).ID == "" })

	// Everything else is there however long that lasts.
	w.later(100 * week)
	w.cleanUp()
	if o := find(three); o.State != "running" || o.DeleteAt != nil || !alpha.of(three).State.Running {
		t.Errorf("%+v", o)
	}
	w.ask(202, "DELETE", "/nodes/api/orphans/alpha/container/"+three, nil, nil)
	w.until("the orphan is gone", func() bool { return find(three).ID == "" })
	if alpha.of(three).ID != "" || len(w.orphans()) != 0 {
		t.Errorf("%+v", w.orphans())
	}
	if c, ok := alpha.d.Container(stranger); !ok || !c.State.Running {
		t.Error("a container without a label was touched")
	}
	if _, ok := alpha.volume(other.DockerName); !ok || !alpha.of(two).State.Running {
		t.Error("the other container is not as it was")
	}

	// The id is free again, and nothing of before comes back.
	if c := w.put(201, one, body); c.Generation != 1 || c.Volumes[0].ID == volume.ID {
		t.Errorf("%+v", c)
	}
	w.reaches(one, "running", 1)
}

func TestTheServiceIsAway(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 4000)
	alpha.d.Load("app:1", enginetest.Image{})
	for _, id := range []string{one, two, three} {
		w.put(201, id, request("app:1", 500, withSecrets, withVolume))
		w.reaches(id, "running", 1)
	}
	before := []enginetest.Container{alpha.of(one), alpha.of(two), alpha.of(three)}
	unchanged := func() {
		t.Helper()
		for _, c := range before {
			alpha.same(c)
		}
	}

	alpha.line.cut()
	w.until("the agent notices", func() bool { return strings.HasPrefix(alpha.status().Service, "no answer") })
	alpha.stop()
	unchanged()
	calls := len(alpha.d.Calls())
	alpha.start()
	w.until("the new process knows them", func() bool {
		st := alpha.status()
		return strings.HasPrefix(st.Service, "no answer") && st.Wanted == 3 && st.Running == 3
	})
	if done := alpha.writes(calls); len(done) != 0 {
		t.Errorf("without a list from the service it does %q", done)
	}

	w.later(61 * time.Second)
	if c := w.view(one); c.State != "node-away" || c.LastState == nil || *c.LastState != "running" {
		t.Errorf("%+v", c)
	}
	if c := w.post(one, "stop"); c.Wanted != "stopped" || c.State != "node-away" {
		t.Errorf("%+v", c)
	}
	w.ask(202, "DELETE", containersPath+"/"+two, nil, nil)
	w.refused(503, "node-away", "GET", containersPath+"/"+three+"/logs", nil)
	unchanged() // it cannot know yet

	alpha.line.mend()
	c := w.reaches(one, "stopped", 1)
	if now := alpha.of(one); now.ID != before[0].ID || now.State.Running || c.FinishedAt == nil {
		t.Errorf("%+v", now)
	}
	w.until("the other one is gone", func() bool { return w.unknown(two) })
	if alpha.of(two).ID != "" {
		t.Error("it is still in Docker")
	}
	w.reaches(three, "running", 1)
	alpha.same(before[2])
}

func TestTheAgentIsUpdated(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 8000)
	alpha.d.Load("app:1", enginetest.Image{})
	alpha.d.Publish("app:2", enginetest.Image{})
	w.put(201, one, request("app:1", 500, withVolume, withSecrets))
	w.put(201, two, request("app:1", 500, policy("always")))
	w.put(201, three, request("app:1", 500))
	w.put(201, four, request("nobody/has-it:1", 500))
	w.reaches(one, "running", 1)
	w.reaches(two, "running", 1)
	w.reaches(three, "running", 1)
	w.reaches(four, "failed", 1)
	w.post(two, "stop")
	w.reaches(two, "stopped", 1)
	alpha.d.Exit(alpha.of(three).Name, 3)
	w.reaches(three, "exited", 1)
	release := alpha.d.HoldPull("app:2")
	w.put(201, five, request("app:2", 500, withVolume))
	w.reaches(five, "pulling", 1)
	w.until("the inspect document is there", func() bool { return w.view(one).Inspect != nil })
	before := []enginetest.Container{alpha.of(one), alpha.of(two), alpha.of(three)}

	alpha.stop()
	calls := len(alpha.d.Calls())
	stopped := w.now()
	alpha.start()
	w.until("the new process has reported", func() bool { c := w.view(one); return c.ReportedAt != nil && c.ReportedAt.After(stopped) })
	w.until("the limit is sent again", func() bool {
		return slices.Contains(alpha.writes(calls), "POST /containers/"+alpha.of(one).ID+"/update")
	})
	states := map[string]string{one: "running", two: "stopped", three: "exited", four: "failed", five: "pulling"}
	for id, state := range states {
		if id == five {
			w.reaches(id, state, 1)
		} else if c := w.view(id); c.State != state || c.Generation != 1 {
			t.Errorf("after the update: %+v", c)
		}
	}
	release()
	w.reaches(five, "running", 1)
	if c := w.view(three); c.ExitCode == nil || *c.ExitCode != 3 {
		t.Errorf("%+v", c)
	}
	for _, c := range before {
		alpha.same(c)
	}
	made := "POST /containers/" + alpha.of(five).ID + "/start"
	limit := "POST /containers/" + alpha.of(one).ID + "/update" // the limit of what runs is sent again: only the answer tells that it is in force
	want := []string{made, limit, "POST /containers/create", "POST /images/create", "POST /volumes/create"}
	slices.Sort(want)
	if got := alpha.writes(calls); !slices.Equal(got, want) {
		t.Errorf("the new process did\n%q, want\n%q", got, want)
	}

	// It opens the secrets of before.
	w.post(one, "stop")
	w.post(one, "start")
	w.reaches(one, "running", 2)
	if env := alpha.of(one).Config.Env; !slices.Contains(env, "TOKEN="+token) {
		t.Error("the secret is not there")
	}
}

func TestTheMachineBootsWithoutTheService(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 8000)
	alpha.d.Load("app:1", enginetest.Image{})
	policies := map[string]string{one: "no", two: "always", three: "no", four: "unless-stopped", five: "always"}
	for id, name := range policies {
		w.put(201, id, request("app:1", 500, policy(name), withVolume, withSecrets))
	}
	for id := range policies {
		w.reaches(id, "running", 1)
	}
	w.post(two, "stop")
	w.reaches(two, "stopped", 1)
	alpha.d.Exit(alpha.of(three).Name, 0)
	w.reaches(three, "exited", 1)
	w.later(31 * time.Second) // until then its end can be that of the machine
	w.until("the end is noted", func() bool {
		raw, _ := os.ReadFile(alpha.path("own/containers.state"))
		var notes struct {
			Containers map[string]struct{ Exit struct{ Container string } }
		}
		return json.Unmarshal(raw, &notes) == nil && notes.Containers[three].Exit.Container != ""
	})
	before := map[string]enginetest.Container{}
	for id := range policies {
		before[id] = alpha.of(id)
	}

	alpha.line.cut()
	alpha.stop()
	alpha.d.Reboot()
	booted := alpha.d.StartedAt()
	alpha.start()
	ran := func(id string) bool {
		c := alpha.of(id)
		return c.State.Running && c.ID == before[id].ID && !c.State.StartedAt.Before(booted)
	}
	w.until("what ran runs again", func() bool { return ran(one) && ran(four) && ran(five) })
	w.until("what was stopped is stopped", func() bool { return !alpha.of(two).State.Running })
	w.until("the agent knows it", func() bool {
		st := alpha.status()
		return strings.HasPrefix(st.Service, "no answer") && st.Wanted == 4 && st.Running == 3
	})
	alpha.same(before[three])

	alpha.line.mend()
	w.until("the service hears of it", func() bool {
		c := w.view(one)
		return c.StartedAt != nil && !c.StartedAt.Before(booted.Truncate(time.Microsecond))
	})
	for id := range policies {
		state := map[string]string{two: "stopped", three: "exited"}[id]
		if state == "" {
			state = "running"
		}
		w.reaches(id, state, 1)
		if now := alpha.of(id); now.ID != before[id].ID || now.State.Running != (state == "running") {
			t.Errorf("%s: %+v", id, now)
		}
	}
	alpha.same(before[three])
}

func TestTheDatabaseIsLost(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	alpha, beta := w.join("alpha", 4000), w.join("beta", 2000)
	alpha.d.Load("app:1", enginetest.Image{})
	body := request("app:1", 500, withVolume, withSecrets)
	first := w.put(201, one, body)
	if first.Node.Target != "alpha" {
		t.Fatalf("%+v", first)
	}
	w.put(201, two, body)
	w.reaches(one, "running", 1)
	w.reaches(two, "running", 1)
	volume := first.Volumes[0]
	alpha.d.SetVolume(volume.DockerName, 4711)
	before := []enginetest.Container{alpha.of(one), alpha.of(two)}
	beta.has(16000) // now a new container would get beta

	// The service comes back with an empty database: nobody was connected meanwhile.
	alpha.line.cut()
	beta.line.cut()
	calls := len(alpha.d.Calls())
	for _, table := range []string{"container", "container_volume", "docker_agent", "reported_container", "reported_volume", "shared_volume", "orphan_removal"} {
		w.Exec(t, "DELETE FROM "+table)
	}
	w.Exec(t, "UPDATE workload SET revision = 0")
	alpha.line.mend()
	beta.line.mend()

	w.until("the agent has the empty list", func() bool { return alpha.status().Wanted == 0 })
	if done := alpha.writes(calls); len(done) != 0 {
		t.Errorf("because of the empty list it does %q", done)
	}
	// The node says at once what it has, and not only with its next report in up to 30 s: until then the service gives the
	// same request to another node, and there are two of it.
	mended := time.Now()
	w.until("alpha has reported", func() bool { return w.reported("alpha") })
	if took := time.Since(mended); took > 10*time.Second {
		t.Errorf("that took %v", took)
	}
	// Beta had an empty list before too, so its next report can take as long as that. A new process sends one at once.
	beta.stop()
	beta.start()
	w.until("beta has reported", func() bool { return w.reported("beta") })
	orphans := func(want int) {
		t.Helper()
		all := w.orphans()
		if len(all) != want {
			t.Errorf("%d orphans, want %d", len(all), want)
		}
		for _, o := range all {
			if o.DeleteAt != nil || o.Node.Target != "alpha" || o.State != map[string]string{"container": "running", "volume": "kept"}[o.Kind] {
				t.Errorf("%+v", o)
			}
		}
	}
	orphans(4)
	for _, c := range before {
		alpha.same(c)
	}

	c := w.put(201, one, body)
	if c.Node.Target != "alpha" || c.Generation != 2 || len(c.Volumes) != 1 || c.Volumes[0].ID != volume.ID || c.Volumes[0].DockerName != volume.DockerName {
		t.Fatalf("%+v", c)
	}
	w.reaches(one, "running", 2)
	if v, _ := alpha.volume(volume.DockerName); v.Bytes != 4711 || v.Containers != 1 {
		t.Errorf("%+v", v)
	}
	w.later(100 * week)
	w.cleanUp()
	orphans(2) // those of the other container, for ever
	alpha.same(before[1])
	if len(beta.d.Containers()) != 0 {
		t.Error("beta has got something")
	}
}

// A volume is removed and the container started, before its node does either. With away, the node hears of both at once; without,
// it may be anywhere in between, also before the stop.
func TestAVolumeIsRemovedAndTheContainerStarted(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 4000)
	alpha.d.Load("app:1", enginetest.Image{})
	c := w.put(201, one, request("app:1", 500, withVolume, withSecrets))
	for generation, away := range []bool{true, false, false, false, true} {
		generation := int64(generation) + 1
		w.reaches(one, "running", generation)
		old, before := c.Volumes[0], alpha.of(one)
		alpha.d.SetVolume(old.DockerName, 4711)
		w.refused(409, "volume-in-use", "DELETE", containersPath+"/"+one+"/volumes/work", nil)
		if away {
			alpha.line.cut()
		}
		w.post(one, "stop")
		w.ask(202, "DELETE", containersPath+"/"+one+"/volumes/work", nil, &c)
		if len(c.Volumes) != 0 {
			t.Errorf("%+v", c.Volumes)
		}
		c = w.post(one, "start")
		if c.Generation != generation+1 || len(c.Volumes) != 1 || c.Volumes[0].ID == old.ID || c.Volumes[0].DockerName != old.DockerName {
			t.Fatalf("%+v", c)
		}
		if away {
			alpha.same(before)
			alpha.line.mend()
		}
		w.reaches(one, "running", generation+1)
		if v, ok := alpha.volume(old.DockerName); !ok || v.Bytes == 4711 || v.Labels["qits.nodes.id"] != c.Volumes[0].ID || alpha.of(one).ID == before.ID {
			t.Errorf("generation %d has not got an empty volume of its own: %+v", generation+1, v)
		}
		w.until("the old volume is forgotten", func() bool {
			var n int
			err := w.Pool.QueryRow(t.Context(), "SELECT count(*) FROM container_volume").Scan(&n)
			return err == nil && n == 1
		})
		if len(w.orphans()) != 0 || !slices.Equal(alpha.d.VolumeNames(), []string{old.DockerName}) {
			t.Errorf("%+v %q", w.orphans(), alpha.d.VolumeNames())
		}
	}
}
