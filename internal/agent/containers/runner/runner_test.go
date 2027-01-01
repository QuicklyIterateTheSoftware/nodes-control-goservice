package runner

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
	"qits.wohlben.eu/qits-integrations-golib/docker"
)

func TestALifeOfAContainer(t *testing.T) {
	w := newWorld(t)
	c := wanted(one, 1)
	c.Spec.Volumes = []control.Mount{{ID: vol, Name: "work", DockerName: "nodes-" + one + "-work", Path: "/work"}, {ID: vol, Name: "work", DockerName: "nodes-" + one + "-work", Path: "/ro", ReadOnly: true}}
	c.Spec.SharedVolumes = []control.Mount{{ID: vol2, Name: "m2", DockerName: "m2", Path: "/m2"}}
	w.ask(c)
	w.reaches(one, control.StateRunning, 1)
	w.rests()
	r := w.report(one)
	if r.Consumer != "test" || r.Image != "app:1" || r.StartedAt == nil || r.ExitCode != nil || r.ImageDigest == nil || r.InspectHash == nil || r.Health != "none" {
		t.Errorf("%+v", r)
	}
	w.until("the volumes are reported", func() bool { r, _ := w.r.Report(); return len(r.Volumes) == 2 })
	all, _ := w.r.Report()
	if v := all.Volumes; !v[0].Shared || v[0].ID != vol2 || v[1].Shared || v[1].ID != vol || v[1].Name != "work" || v[1].Consumer != "test" {
		t.Errorf("%+v", v)
	}
	if d := all.Docker; d == nil || d.Version != "29.1.0" || d.Swarm != "none" || !d.KVM || d.Architecture != "amd64" {
		t.Errorf("%+v", d)
	}
	first := w.container(one).ID

	// The same list again changes nothing, and is carried out at once.
	calls := len(w.d.Calls())
	w.tell()
	if w.applied() != w.revision || len(w.d.Calls()) != calls {
		t.Errorf("a list with nothing new: %d of %d", w.applied(), w.revision)
	}

	// The next generation: the same volumes.
	w.change(one, func(c *control.WantedContainer) { c.Generation = 2 })
	w.reaches(one, control.StateRunning, 2)
	if w.container(one).ID == first || len(w.d.Containers()) != 1 {
		t.Error("the old container is still there")
	}

	w.change(one, func(c *control.WantedContainer) { c.Wanted = control.WantedStopped })
	w.reaches(one, control.StateStopped, 2)
	if c := w.container(one); c.State.Running {
		t.Error("it runs")
	}
	w.carriedOut()

	w.change(one, func(c *control.WantedContainer) { c.Wanted = control.WantedEnded })
	w.carriedOut()
	if w.there(one) || w.report(one).ID != "" || len(w.d.VolumeNames()) != 2 {
		t.Errorf("after the end: %v", w.d.VolumeNames())
	}
	if n := w.r.notes.get(one); n != (note{}) {
		t.Errorf("notes are left: %+v", n)
	}
	delete(w.want, one)
	w.removals = []control.Removal{{Kind: control.RemoveVolume, ID: vol}}
	w.tell()
	w.carriedOut()
	if v := w.d.VolumeNames(); !slices.Equal(v, []string{"m2"}) {
		t.Errorf("%v", v)
	}
}

// Nothing but an end and a removal removes, and what lacks the label is never touched.
func TestWhatIsLeftAlone(t *testing.T) {
	w := silence(t)
	stranger := w.raw("nodes-"+one, map[string]string{"x": "y"}, true)
	orphan := w.raw("other", map[string]string{labelID: two, labelGeneration: "4", labelConsumer: "old"}, true)
	stopped := w.raw("another", map[string]string{labelID: "no uuid"}, false)
	w.revision = 1 // an empty list
	w.start()
	w.reaches(two, control.StateRunning, 4)
	w.carriedOut()
	if r := w.report("no uuid"); r.State != control.StateStopped {
		t.Errorf("%+v", r)
	}
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateFailed, 1)
	if p := problem(w.report(one)); !strings.Contains(p, "not of this network") {
		t.Error(p)
	}
	w.change(one, func(c *control.WantedContainer) { c.Wanted = control.WantedEnded })
	w.carriedOut()
	w.later(2 * lookEvery)
	w.rests()
	for _, id := range []string{stranger, orphan} {
		if c, ok := w.d.Container(id); !ok || !c.State.Running {
			t.Errorf("%s was touched", c.Name)
		}
	}
	if _, ok := w.d.Container(stopped); !ok {
		t.Error("the stopped one is gone")
	}
	// It is another node now: everything stays.
	l := &control.WantedList{Version: 1, Network: control.ContainerNetwork{ID: two, Name: "nodes-containers"}}
	w.r.Take(l)
	w.rests()
	if w.applied() != 0 || len(w.d.Containers()) != 3 {
		t.Error("another node")
	}
	// A removal by the label.
	w.removals = []control.Removal{{Kind: control.RemoveContainer, ID: two}, {Kind: control.RemoveContainer, ID: "no uuid"}}
	delete(w.want, one)
	w.tell()
	w.carriedOut()
	if all := w.d.Containers(); len(all) != 1 || all[0].ID != stranger {
		t.Errorf("%+v", all)
	}
}

func TestTwoWithTheSameLabel(t *testing.T) {
	w := silence(t)
	stale := w.raw("stale", map[string]string{labelID: two, labelGeneration: "1"}, true)
	w.raw("newest", map[string]string{labelID: two, labelGeneration: "2"}, true)
	w.revision = 1
	w.start()
	w.reaches(two, control.StateRunning, 2)
	w.rests()
	r, _ := w.r.Report()
	if len(r.Containers) != 1 {
		t.Errorf("%s", show(r))
	}
	if _, ok := w.d.Container(stale); !ok {
		t.Error("an orphan was removed")
	}
	c := wanted(two, 2) // now it is one of the list, and the older generation goes
	w.ask(c)
	w.until("the older one is gone", func() bool { _, ok := w.d.Container(stale); return !ok })
	if w.count("POST /containers/create") != 2 { // those of this test
		t.Error("it made a container")
	}
	w.change(two, func(c *control.WantedContainer) { c.Generation = 1 })
	w.until("it says that a newer one is here", func() bool { return strings.Contains(problem(w.report(two)), "newer") })
	if c, _ := w.d.Container("newest"); !c.State.Running {
		t.Error("the newer one was ended")
	}
	// Two volumes with the same label, too.
	_, _ = engine.New(w.d.Socket).CreateVolume(t.Context(), "v1", map[string]string{labelID: vol})
	_, _ = engine.New(w.d.Socket).CreateVolume(t.Context(), "v2", map[string]string{labelID: vol})
	w.rests()
	if r, _ := w.r.Report(); len(r.Volumes) != 1 {
		t.Errorf("%s", show(r))
	}
}

func TestTheSpec(t *testing.T) {
	w := newWorld(t)
	w.d.Load("tool:1", enginetest.Image{Entrypoint: []string{"/tool"}})
	w.secrets[one] = containers.Secrets{Values: map[string]string{"TOKEN": "hush-hush", "BOTH": "from the secrets"}}
	c := wanted(one, 7)
	c.SecretNames = []string{"BOTH", "TOKEN"}
	stop, sub := 42, "a/b"
	c.Spec = control.ContainerSpec{Image: "tool:1", Entrypoint: []string{"/x"}, Command: []string{"y"}, WorkingDirectory: "/w", User: "1000", Groups: []string{"5"},
		Environment: map[string]string{"A": "1", "BOTH": "public"}, Devices: []string{kvm, "/dev/fuse"}, Restart: control.RestartPolicy{Policy: "on-failure", MaximumRetries: 3},
		Init: true, SharedMemoryMb: 32, StopTimeoutSeconds: &stop, DropCapabilities: true, ImageBuilds: true,
		SharedVolumes: []control.Mount{{ID: vol, Name: "m2", DockerName: "m2", Path: "/m2", Subpath: &sub}}}
	if _, err := engine.New(w.d.Socket).CreateVolume(t.Context(), "m2", nil); err != nil { // one that is there is used
		t.Fatal(err)
	}
	w.d.SetVolume("m2", 5, "a/b")
	w.ask(c)
	w.reaches(one, control.StateRunning, 7)
	got := w.container(one).Config
	h := got.HostConfig
	if !slices.Equal(got.Env, []string{"A=1", "BOTH=from the secrets", "TOKEN=hush-hush"}) || got.User != "1000:1000" || got.WorkingDir != "/w" || *got.StopTimeout != 42 ||
		!slices.Equal(got.Entrypoint, []string{"/x"}) || !slices.Equal(got.Cmd, []string{"y"}) {
		t.Errorf("%+v", got)
	}
	if h.Memory != 64<<20 || h.MemorySwap != 64<<20 || h.NetworkMode != "nodes-containers" || !slices.Equal(h.GroupAdd, []string{"5", "104"}) || len(h.Devices) != 2 || !*h.Init || h.ShmSize != 32<<20 ||
		h.RestartPolicy != (engine.RestartPolicy{Name: "on-failure", MaximumRetryCount: 3}) || h.Mounts[0].VolumeOptions.Subpath != "a/b" {
		t.Errorf("%+v", h)
	}
	if !slices.Equal(h.CapDrop, []string{"ALL"}) || !slices.Equal(h.CapAdd, []string{"SETGID", "SETUID"}) || !slices.Equal(h.SecurityOpt, []string{"seccomp=" + docker.SeccompProfile, "apparmor=unconfined"}) {
		t.Errorf("%+v %+v %.300q", h.CapDrop, h.CapAdd, h.SecurityOpt)
	}
	if l := got.Labels; l[labelID] != one || l[labelGeneration] != "7" || l[labelConsumer] != "test" || l[labelSecrets] != "BOTH,TOKEN" || len(l) != 4 {
		t.Errorf("%v", l)
	}
	n, err := engine.New(w.d.Socket).Network(t.Context(), "nodes-containers")
	if err != nil || n.Driver != "bridge" || n.Options["com.docker.network.bridge.enable_icc"] != "false" || n.Labels[labelID] != node {
		t.Errorf("%+v %v", n, err)
	}
	w.quiet("hush-hush", "from the secrets")

	// Without AppArmor nothing is said of it, and a plain container has none of all this.
	w.d.SetAppArmor(false)
	w.rests()
	c.Generation = 8
	w.ask(c)
	w.reaches(one, control.StateRunning, 8)
	if o := w.container(one).Config.HostConfig.SecurityOpt; len(o) != 1 {
		t.Errorf("%d options", len(o))
	}
	plain := wanted(two, 1)
	plain.Spec.NoNewPrivileges = true
	plain.Spec.Network = "bridge"
	w.ask(plain)
	w.reaches(two, control.StateRunning, 1)
	h = w.container(two).Config.HostConfig
	if h.NetworkMode != "bridge" || h.CapDrop != nil || h.CapAdd != nil || h.Devices != nil || h.GroupAdd != nil || *h.Init || !slices.Equal(h.SecurityOpt, []string{"no-new-privileges"}) {
		t.Errorf("%+v", h)
	}
	if _, ok := w.container(two).Config.Labels[labelSecrets]; !ok {
		t.Error("without secrets the label has to say so")
	}
}

func TestWithoutKVM(t *testing.T) {
	w := silence(t)
	w.device = func(string) (int, bool) { return 0, false }
	w.start()
	c := wanted(one, 1)
	c.Spec.Devices = []string{kvm}
	w.ask(c)
	w.reaches(one, control.StateFailed, 1)
	if r, _ := w.r.Report(); r.Docker.KVM || !strings.Contains(problem(w.report(one)), kvm) {
		t.Error(show(r))
	}
}

func TestTheNetworkIsMadeAgain(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.rests()
	w.d.RemoveNetwork("nodes-containers")
	w.later(lookEvery)
	c := engine.New(w.d.Socket)
	w.until("the network is there again", func() bool { _, err := c.Network(t.Context(), "nodes-containers"); return err == nil })
	// One that is not ours is not used.
	w.d.RemoveNetwork("nodes-containers")
	if _, err := c.CreateNetwork(t.Context(), engine.NetworkSpec{Name: "nodes-containers"}); err != nil {
		t.Fatal(err)
	}
	w.ask(wanted(two, 1))
	w.reaches(two, control.StateFailed, 1)
}

func TestMemory(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	id := w.container(one).ID
	for _, mb := range []int64{512, 32} {
		w.change(one, func(c *control.WantedContainer) { c.MemoryMb = mb })
		w.until("the limit is another", func() bool {
			h := w.container(one).Config.HostConfig
			return h.Memory == mb<<20 && h.MemorySwap == mb<<20
		})
	}
	w.rests()
	w.d.Fail("POST", "/containers/"+id+"/update", 500, "the kernel says no")
	w.change(one, func(c *control.WantedContainer) { c.MemoryMb = 16 })
	w.until("the refusal is told", func() bool { return strings.Contains(problem(w.report(one)), "the kernel says no") })
	w.later(lookEvery)
	w.rests()
	if c := w.container(one); c.ID != id || !c.State.Running || c.Config.HostConfig.Memory != 32<<20 || w.report(one).State != control.StateRunning {
		t.Errorf("after a refusal: %+v", c)
	}
	w.later(memoryAgain)
	w.until("it is tried again", func() bool {
		return w.container(one).Config.HostConfig.Memory == 16<<20 && problem(w.report(one)) == ""
	})

	w.d.SetMemory(named(one), 9<<20, 2<<20)
	w.later(measureEvery)
	w.until("the memory is measured", func() bool { m := w.report(one).MemoryUsedBytes; return m != nil && *m == 7<<20 })
}

// inForce is the limit that is reported, and the number that it belongs to, 0 for none.
func (w *world) inForce(id string) (mb, change int64) {
	r := w.report(id)
	if r.LimitMb != nil {
		mb = *r.LimitMb
	}
	if r.LimitChange != nil {
		change = *r.LimitChange
	}
	return mb, change
}

func (w *world) limitTo(id string, mb, change int64) {
	w.change(id, func(c *control.WantedContainer) { c.MemoryMb, c.MemoryChange = mb, change })
}

// A limit is reported with the number of the change that it belongs to, and never with that of a later one.
func TestTheLimitInForce(t *testing.T) {
	w := silence(t)
	w.timeout = 100 * time.Millisecond
	w.start()
	is := func(what string, mb, change int64) {
		t.Helper()
		w.until(what, func() bool { m, c := w.inForce(one); return m == mb && c == change })
	}
	w.ask(wanted(one, 1)) // of a control service that has no numbers
	is("the first limit", 64, 0)
	w.limitTo(one, 64, 7)
	is("the same limit has a number now", 64, 7)

	// 6000, 128 and 6000 again: while the second change is under way, the first 6000 is not that of the third.
	w.limitTo(one, 6000, 8)
	is("6000", 6000, 8)
	release := w.d.HoldUpdate(named(one))
	w.limitTo(one, 128, 9)
	w.until("the update arrives", func() bool { return w.container(one).Config.HostConfig.Memory == 128<<20 })
	w.limitTo(one, 6000, 10)
	if mb, change := w.inForce(one); change >= 9 {
		t.Errorf("%d MiB of change %d, while Docker has not answered the change 9", mb, change)
	}
	release()
	is("6000 again", 6000, 10)
	// Two changes that the agent sees as one: the limit is the same, and the number is the later one.
	w.limitTo(one, 6000, 12)
	is("a later number", 6000, 12)

	// A change whose answer is lost is not in force, though Docker shows it. It is made again.
	release = w.d.HoldUpdate(named(one))
	w.limitTo(one, 256, 13)
	w.until("the limit is not known", func() bool { return w.report(one).LimitMb == nil })
	if w.container(one).Config.HostConfig.Memory != 256<<20 {
		t.Error("Docker does not show it")
	}
	w.rests()
	if mb, change := w.inForce(one); mb != 0 || change != 0 {
		t.Errorf("%d MiB of change %d", mb, change)
	}
	release()
	updates := w.updates()
	w.later(tryAgain)
	is("256", 256, 13)
	if w.updates() != updates+1 {
		t.Errorf("%d updates more, not 1", w.updates()-updates)
	}

	// One that Docker refuses leaves the one before in force, with its number.
	w.d.Fail("POST", "/containers/"+w.container(one).ID+"/update", 500, "the kernel says no")
	w.limitTo(one, 16, 14)
	w.until("the refusal is told", func() bool { return strings.Contains(problem(w.report(one)), "the kernel says no") })
	is("the one before", 256, 13)
	w.limitTo(one, 32, 15)
	is("the next one", 32, 15)

	// After a restart the agent knows what is wanted, and Docker what is in force.
	w.stop()
	w.start()
	is("after a restart", 32, 15)
	w.d.Exit(named(one), 0)
	w.until("one that has ended has no limit", func() bool {
		r := w.report(one)
		return r.State == control.StateExited && r.LimitMb == nil && r.LimitChange == nil
	})
}

// updates is how often a limit was changed.
func (w *world) updates() (n int) {
	for _, c := range w.d.Calls() {
		if strings.HasPrefix(c, "POST /containers/") && strings.HasSuffix(c, "/update") {
			n++
		}
	}
	return n
}

func named(id string) string { return "nodes-" + id }

func TestVolumeSizes(t *testing.T) {
	w := newWorld(t)
	c := wanted(one, 1)
	c.Spec.Volumes = []control.Mount{{ID: vol, Name: "work", DockerName: "nodes-w", Path: "/work"}}
	w.ask(c)
	w.reaches(one, control.StateRunning, 1)
	w.d.SetVolume("nodes-w", 77)
	w.later(sizesEvery)
	w.until("the size is reported", func() bool {
		r, _ := w.r.Report()
		return len(r.Volumes) == 1 && r.Volumes[0].SizeBytes != nil && *r.Volumes[0].SizeBytes == 77
	})
}

// A volume was to be removed and the container started again, with a new volume of the old name, before the node did either.
func TestAVolumeOfTheSameName(t *testing.T) {
	const name = "nodes-" + one + "-work"
	mount := func(id string) []control.Mount {
		return []control.Mount{{ID: id, Name: "work", DockerName: name, Path: "/work"}}
	}
	id := func(w *world) string {
		v, _ := engine.New(w.d.Socket).Volume(w.t.Context(), name)
		return v.Labels[labelID]
	}

	w := newWorld(t)
	c := wanted(one, 1)
	c.Spec.Volumes = mount(vol)
	w.ask(c)
	w.reaches(one, control.StateRunning, 1)

	// Another one still uses it: that is no failure.
	user, _, err := engine.New(w.d.Socket).Create(t.Context(), engine.Spec{Name: "user", Image: "app:1", Mounts: []engine.Mount{{Volume: name, Target: "/x"}}})
	if err != nil {
		t.Fatal(err)
	}
	c.Generation, c.Spec.Volumes = 2, mount(vol2)
	w.want[one] = c
	w.removals = []control.Removal{{Kind: control.RemoveVolume, ID: vol}}
	w.tell()
	w.until("it waits", func() bool { return strings.Contains(problem(w.report(one)), "waits until the volume") })
	if r := w.report(one); r.State != control.StateStarting || r.Generation != 2 || id(w) != vol || w.applied() == w.revision {
		t.Errorf("%+v", r)
	}
	w.d.Vanish(user)
	w.later(tryAgain)
	w.reaches(one, control.StateRunning, 2)
	w.carriedOut()
	if id(w) != vol2 {
		t.Error("it is the old volume")
	}
	// The removal stays in the list for a while, and must not hit the new one.
	w.rests()
	if id(w) != vol2 || w.report(one).State != control.StateRunning {
		t.Error("the new volume was removed")
	}

	// Without a removal it is a failure, and the volume stays.
	c.Generation, c.Spec.Volumes = 3, mount(two)
	w.want[one], w.removals = c, nil
	w.tell()
	w.reaches(one, control.StateFailed, 3)
	if p := problem(w.report(one)); !strings.Contains(p, "volume work") || id(w) != vol2 {
		t.Error(p)
	}
}

// Docker keeps a volume as long as a container has it, also a stopped one.
func TestAVolumeOfAStoppedContainer(t *testing.T) {
	w := newWorld(t)
	c := wanted(one, 1)
	c.Spec.Volumes = []control.Mount{{ID: vol, Name: "work", DockerName: "nodes-w", Path: "/work"}}
	w.ask(c)
	w.reaches(one, control.StateRunning, 1)
	c.Wanted = control.WantedStopped
	w.ask(c)
	w.reaches(one, control.StateStopped, 1)
	c.Spec.Volumes = nil
	w.want[one] = c
	w.removals = []control.Removal{{Kind: control.RemoveVolume, ID: vol}}
	w.tell()
	w.carriedOut()
	w.rests()
	if len(w.d.VolumeNames()) != 0 || w.report(one).State != control.StateStopped {
		t.Errorf("%v %+v", w.d.VolumeNames(), w.report(one))
	}
	w.stop()
	w.start()
	w.reaches(one, control.StateStopped, 1)
}

func TestGone(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.d.Vanish(named(one))
	w.reaches(one, control.StateGone, 1)
	w.stop()
	w.start()
	w.reaches(one, control.StateGone, 1)
	w.later(lookEvery)
	w.rests()
	if w.count("POST /containers/create") != 1 {
		t.Error("it was made again")
	}
	w.change(one, func(c *control.WantedContainer) { c.Generation = 2 })
	w.reaches(one, control.StateRunning, 2)
}

func TestFailures(t *testing.T) {
	sub := "missing"
	for name, c := range map[string]struct {
		set    func(w *world, c *control.WantedContainer)
		says   string
		there  bool // the container stays
		undoes func(w *world)
	}{
		"create": {func(w *world, _ *control.WantedContainer) {
			w.d.Fail("POST", "/containers/create", 500, "no create with hush-hush")
		}, "no create with ***", false, nil},
		"start":   {func(w *world, _ *control.WantedContainer) { w.d.SetDevices() }, "/dev/fuse", true, func(w *world) { w.d.SetDevices("/dev/fuse") }},
		"subpath": {func(w *world, c *control.WantedContainer) { c.Spec.SharedVolumes[0].Subpath = &sub }, "cannot access path", true, func(w *world) { w.d.SetVolume("m2", 1, sub) }},
		"network": {func(w *world, c *control.WantedContainer) { c.Spec.Network = "nowhere" }, "network nowhere not found", true, func(w *world) {
			_, _ = engine.New(w.d.Socket).CreateNetwork(w.t.Context(), engine.NetworkSpec{Name: "nowhere"})
		}},
		"no image": {func(_ *world, c *control.WantedContainer) { c.Spec.Image = "nothing:1" }, "could not be pulled", false, func(w *world) { w.d.Publish("nothing:1", enginetest.Image{}) }},
		"bad name": {func(_ *world, c *control.WantedContainer) { c.Spec.Image = "Not An Image" }, "is not the name of an image", false, nil},
		"secrets":  {func(w *world, _ *control.WantedContainer) { w.openErr = containers.ErrOtherKey }, "request the container again", false, func(w *world) { w.openErr = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.secrets[one] = containers.Secrets{Values: map[string]string{"T": "hush-hush"}}
			w.ask(wanted(two, 1)) // another one, which nothing of this concerns
			w.reaches(two, control.StateRunning, 1)
			r := wanted(one, 1)
			r.SecretNames = []string{"T"}
			r.Spec.Devices = []string{"/dev/fuse"}
			r.Spec.SharedVolumes = []control.Mount{{ID: vol, Name: "m2", DockerName: "m2", Path: "/m2"}}
			c.set(w, &r)
			w.ask(r)
			w.reaches(one, control.StateFailed, 1)
			if p := problem(w.report(one)); !strings.Contains(p, c.says) {
				t.Error(p)
			}
			if c.undoes != nil {
				c.undoes(w)
			}
			starts, creates := w.starts(), w.count("POST /containers/create")
			w.later(2 * lookEvery)
			w.rests()
			w.stop()
			w.start()
			w.reaches(one, control.StateFailed, 1)
			w.rests()
			if w.starts() != starts || w.count("POST /containers/create") != creates || w.there(one) != c.there || w.report(two).State != control.StateRunning {
				t.Error("it was tried again")
			}
			w.quiet("hush-hush")
			r.Generation, r.Spec.Image = 2, "app:1"
			if name == "no image" {
				r.Spec.Image = "nothing:1"
			}
			w.ask(r)
			w.reaches(one, control.StateRunning, 2)
			if len(w.d.Containers()) != 2 {
				t.Error("the failed container is still there")
			}
		})
	}
}

func TestSubpathsNeedANewerDocker(t *testing.T) {
	w := newWorld(t, enginetest.WithVersion("25.0.0", "1.44"))
	c, sub := wanted(one, 1), "x"
	c.Spec.SharedVolumes = []control.Mount{{ID: vol, Name: "m2", DockerName: "m2", Path: "/m2", Subpath: &sub}}
	w.ask(c)
	w.reaches(one, control.StateFailed, 1)
	if p := problem(w.report(one)); !strings.Contains(p, "Docker 26") {
		t.Error(p)
	}
}

// A fault with one container stops nobody else.
func TestAPanic(t *testing.T) {
	w := silence(t)
	broken := true
	w.device = func(string) (int, bool) {
		if broken {
			panic("the value of a secret")
		}
		return 1, true
	}
	w.start() // the look at Docker panics too
	w.until("the fault is in the log", func() bool { return strings.Contains(w.log.String(), "a fault of the agent") })
	w.mu.Lock()
	good := w.device
	w.device = func(string) (int, bool) { return 1, true }
	w.mu.Unlock()
	w.later(lookEvery)
	w.ask(wanted(two, 1))
	w.reaches(two, control.StateRunning, 1)
	w.rests()
	w.mu.Lock()
	w.device = good
	w.mu.Unlock()
	c := wanted(one, 1)
	c.Spec.Devices = []string{kvm}
	w.ask(c)
	w.until("the fault is told", func() bool { return strings.Contains(problem(w.report(one)), "fault") })
	w.change(two, func(c *control.WantedContainer) { c.Generation = 2 })
	w.reaches(two, control.StateRunning, 2)
	w.mu.Lock()
	w.device = func(string) (int, bool) { return 1, true }
	w.mu.Unlock()
	w.later(lookEvery)
	w.reaches(one, control.StateRunning, 1)
	w.quiet("the value of a secret")
}

func TestDockerIsSilent(t *testing.T) {
	w := silence(t)
	w.timeout = 50 * time.Millisecond
	w.start()
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.rests()
	w.d.Hang()
	w.later(patience)
	w.until("Docker is null", func() bool { r, _ := w.r.Report(); return r.Docker == nil })
	if w.report(one).State != control.StateRunning {
		t.Error("what was known is lost")
	}
	at := time.Now()
	w.ask(wanted(two, 1))
	w.r.Report()
	if time.Since(at) > 20*time.Millisecond {
		t.Error("it waits for Docker")
	}
	w.until("it was tried", func() bool {
		w.r.mu.Lock()
		defer w.r.mu.Unlock()
		it := w.r.items[two]
		return it != nil && strings.Contains(it.trouble, "does not answer")
	})
	w.d.Resume()
	w.later(lookEvery)
	w.reaches(two, control.StateRunning, 1)
	if r, _ := w.r.Report(); r.Docker == nil {
		t.Error("Docker is still null")
	}
}

func TestWithoutDocker(t *testing.T) {
	w := silence(t)
	w.d.Shutdown()
	w.start()
	w.ask(wanted(one, 1))
	w.until("a report without Docker", func() bool { r, ok := w.r.Report(); return ok && r.Docker == nil })
	w.d.Up()
	w.later(lookEvery)
	w.reaches(one, control.StateRunning, 1)
}

// The revision counts only once a whole listing shows that everything is gone that had to go.
func TestTheRevision(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.carriedOut()
	before := w.revision
	release := w.d.HoldRemoval(named(one))
	w.change(one, func(c *control.WantedContainer) { c.Wanted = control.WantedEnded })
	w.reaches(one, control.StateStopping, 1)
	w.until("the removal runs", func() bool { return w.container(one).State.Status == engine.StateRemoving })
	w.tell() // only the revision is another
	w.r.ask(true)
	time.Sleep(20 * time.Millisecond)
	if w.applied() != before {
		t.Errorf("revision %d while the container is there", w.applied())
	}
	release()
	w.carriedOut()
	// One that was never here, and a Docker that is away.
	w.rests()
	w.d.Shutdown()
	before = w.revision
	c := wanted(two, 1)
	c.Wanted = control.WantedEnded
	w.ask(c)
	time.Sleep(20 * time.Millisecond)
	if w.applied() != before {
		t.Error("the revision rose without a listing")
	}
	w.d.Up()
	w.later(lookEvery)
	w.carriedOut()
}

// during runs do in the middle of a look, and returns when that look has ended.
func during(w *world, do func()) {
	var once sync.Once
	w.mu.Lock()
	w.daemon = func() time.Time { once.Do(do); return w.d.StartedAt() }
	w.mu.Unlock()
	w.r.look(w.t.Context(), false) // not asked for: a further look would hide what this one leaves
}

// settledAt is a world at rest that has carried out its list of this revision.
func settledAt(t *testing.T, revision int) *world {
	t.Helper()
	w := newWorld(t)
	w.until("it follows the events", func() bool { w.r.mu.Lock(); defer w.r.mu.Unlock(); return w.r.listening })
	for range revision {
		w.tell()
	}
	w.carriedOut()
	w.rests()
	return w
}

func TestAListDuringALaterLook(t *testing.T) {
	w := settledAt(t, 5)
	during(w, w.tell)
	if n := w.applied(); n != 6 {
		t.Errorf("revision %d, the list is %d", n, w.revision)
	}
}

func TestAListThatWentBackDuringALook(t *testing.T) {
	w := settledAt(t, 10)
	back := w.list()
	back.Revision = 3
	during(w, func() { w.r.Take(back) })
	if n := w.applied(); n > 3 {
		t.Errorf("revision %d, the list is 3", n)
	}
	w.until("3 is reported", func() bool { return w.applied() == 3 })
}

func TestOldNotesAreForgotten(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.d.Vanish(named(one))
	w.reaches(one, control.StateGone, 1)
	c := w.want[one]
	delete(w.want, one)
	w.tell()
	w.rests()
	w.later(24 * time.Hour)
	w.rests()
	w.ask(c) // the list is back, from a backup: it was made already
	w.reaches(one, control.StateGone, 1)
	delete(w.want, one)
	w.tell()
	w.rests()
	w.later(notesKept + time.Hour)
	w.rests()
	if n := w.r.notes.get(one); n != (note{}) {
		t.Errorf("%+v", n)
	}
}
