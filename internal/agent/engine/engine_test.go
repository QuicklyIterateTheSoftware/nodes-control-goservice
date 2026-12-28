package engine_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const mib = 1 << 20

// setup is a Docker that has the image app:1, and a client of it.
func setup(t *testing.T, options ...enginetest.Option) (*enginetest.Engine, *engine.Client) {
	t.Helper()
	d := enginetest.New(t, options...)
	d.Load("app:1", enginetest.Image{HealthCheck: true, Volumes: []string{"/cache"}})
	return d, engine.New(d.Socket)
}

func create(t *testing.T, c *engine.Client, spec engine.Spec) string {
	t.Helper()
	if spec.Image == "" {
		spec.Image = "app:1"
	}
	id, _, err := c.Create(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func start(t *testing.T, c *engine.Client, id string) {
	t.Helper()
	if started, err := c.Start(t.Context(), id); err != nil || !started {
		t.Fatalf("start: %v, %v", started, err)
	}
}

func inspect(t *testing.T, c *engine.Client, id string) engine.Details {
	t.Helper()
	d, err := c.Inspect(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func check(t *testing.T, what string, err error, is func(error) bool) {
	t.Helper()
	if err == nil || !is(err) {
		t.Errorf("%s: %v", what, err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("it did not happen: %s", what)
}

func TestLifeOfAContainer(t *testing.T) {
	d, c := setup(t)
	ctx := t.Context()
	yes, seconds := true, 7
	spec := engine.Spec{Name: "nodes-1", Image: "app:1", Entrypoint: []string{"/run"}, Cmd: []string{"-x"}, Env: []string{"A=b=c", "EMPTY="}, User: "1000:1000",
		Labels: map[string]string{"id": "1"}, WorkingDir: "/work", StopTimeout: &seconds, Memory: 64 * mib, MemorySwap: 64 * mib, NetworkMode: "none",
		Mounts:  []engine.Mount{{Volume: "one", Target: "/a", ReadOnly: true}, {Volume: "one", Target: "/b", Subpath: "sub/dir"}},
		Devices: []engine.Device{{PathOnHost: "/dev/kvm", PathInContainer: "/dev/kvm", CgroupPermissions: "rwm"}}, GroupAdd: []string{"104"},
		Restart: engine.RestartPolicy{Name: "on-failure", MaximumRetryCount: 3}, Init: &yes, ShmSize: mib, CapDrop: []string{"ALL"}, CapAdd: []string{"SETUID"},
		SecurityOpt: []string{"no-new-privileges", `seccomp={"defaultAction":"SCMP_ACT_ERRNO"}`, "apparmor=unconfined"}}
	id := create(t, c, spec)

	got, _ := d.Container("nodes-1")
	h := got.Config.HostConfig
	if got.ID != id || got.Config.User != spec.User || !slices.Equal(got.Config.Env, spec.Env) || !slices.Equal(got.Config.Entrypoint, spec.Entrypoint) ||
		!slices.Equal(got.Config.Cmd, spec.Cmd) || got.Config.WorkingDir != "/work" || *got.Config.StopTimeout != 7 || !maps.Equal(got.Config.Labels, spec.Labels) {
		t.Errorf("created with %+v", got.Config)
	}
	if h.Memory != spec.Memory || h.MemorySwap != spec.MemorySwap || h.NetworkMode != "none" || !slices.Equal(h.Devices, spec.Devices) || !slices.Equal(h.GroupAdd, spec.GroupAdd) ||
		h.RestartPolicy != spec.Restart || !*h.Init || h.ShmSize != mib || !slices.Equal(h.CapDrop, spec.CapDrop) || !slices.Equal(h.CapAdd, spec.CapAdd) || !slices.Equal(h.SecurityOpt, spec.SecurityOpt) {
		t.Errorf("created with %+v", h)
	}
	if len(h.Mounts) != 2 || h.Mounts[0].Type != "volume" || h.Mounts[0].Source != "one" || h.Mounts[0].Target != "/a" || !h.Mounts[0].ReadOnly || h.Mounts[1].VolumeOptions.Subpath != "sub/dir" {
		t.Errorf("mounts %+v", h.Mounts)
	}

	if s := inspect(t, c, id).State; s.Status != engine.StateCreated || !s.StartedAt.IsZero() || !s.FinishedAt.IsZero() {
		t.Errorf("before the start: %+v", s)
	}
	_, err := c.Start(ctx, id)
	check(t, "a start without the subpath", err, engine.IsNotFound)
	if engine.IsNoContainer(err) {
		t.Error("it is the subpath that is missing, not the container")
	}
	if s := inspect(t, c, id).State; s.Status != engine.StateCreated || s.Error == "" {
		t.Errorf("after the failed start: %+v", s)
	}
	d.SetVolume("one", 0, "sub/dir")
	start(t, c, id)
	if started, err := c.Start(ctx, id); started || err != nil {
		t.Errorf("a second start: %v, %v", started, err)
	}
	details := inspect(t, c, "nodes-1")
	if s := details.State; !s.Running || s.StartedAt.IsZero() || s.Health != "starting" || s.Error != "" {
		t.Errorf("running: %+v", s)
	}
	if details.ID != id || details.Name != "nodes-1" || details.Image != "app:1" || !strings.HasPrefix(details.ImageID, "sha256:") || details.Memory != 64*mib || details.Labels["id"] != "1" ||
		len(details.Mounts) != 3 || details.Mounts[0].RW || !details.Mounts[1].RW || !strings.Contains(string(details.Raw), `"A=b=c"`) {
		t.Errorf("details %+v, %s", details, details.Raw)
	}
	if printed := fmt.Sprintf("%v %+v %#v %v %+v", details, details, details, spec, spec); strings.Contains(printed, "b=c") {
		t.Errorf("the environment is printed: %s", printed)
	}
	d.SetHealth(id, "healthy")
	if h := inspect(t, c, id).State.Health; h != "healthy" {
		t.Errorf("health %q", h)
	}

	if _, err := c.UpdateMemory(ctx, id, 128*mib, 128*mib); err != nil {
		t.Error(err)
	}
	if got := inspect(t, c, id); got.Memory != 128*mib || got.MemorySwap != 128*mib || got.Restart != spec.Restart {
		t.Errorf("after the update: %+v", got.Memory)
	}
	_, err = c.UpdateMemory(ctx, id, mib, mib)
	check(t, "too little memory", err, func(err error) bool { return strings.Contains(err.Error(), "400") })
	if _, err := c.UpdateMemory(ctx, id, 0, 0); err == nil {
		t.Error("no memory is taken")
	}

	check(t, "removing one that runs", c.Remove(ctx, id, engine.Removal{}), engine.IsConflict)
	if stopped, err := c.Stop(ctx, id, time.Second); err != nil || !stopped {
		t.Errorf("stop: %v, %v", stopped, err)
	}
	if stopped, err := c.Stop(ctx, id, time.Second); err != nil || stopped {
		t.Errorf("a second stop: %v, %v", stopped, err)
	}
	if s := inspect(t, c, id).State; s.Status != engine.StateExited || s.Running || s.ExitCode != 143 || !s.FinishedAt.After(s.StartedAt) {
		t.Errorf("stopped: %+v", s)
	}
	check(t, "a volume in use", c.RemoveVolume(ctx, "one"), engine.IsConflict)
	if n := len(d.VolumeNames()); n != 2 {
		t.Errorf("%d volumes, not the named and the anonymous one", n)
	}
	if err := c.Remove(ctx, id, engine.Removal{AnonymousVolumes: true}); err != nil {
		t.Error(err)
	}
	if v := d.VolumeNames(); !slices.Equal(v, []string{"one"}) {
		t.Errorf("volumes %v", v)
	}
	if err := c.RemoveVolume(ctx, "one"); err != nil {
		t.Error(err)
	}
	check(t, "a volume that is gone", c.RemoveVolume(ctx, "one"), engine.IsNotFound)

	_, err = c.Inspect(ctx, id)
	check(t, "inspect of nothing", err, engine.IsNoContainer)
	_, err = c.Start(ctx, id)
	check(t, "start of nothing", err, engine.IsNoContainer)
	_, err = c.Stop(ctx, id, 0)
	check(t, "stop of nothing", err, engine.IsNoContainer)
	check(t, "removal of nothing", c.Remove(ctx, id, engine.Removal{Force: true}), engine.IsNoContainer)
	_, err = c.UpdateMemory(ctx, id, 64*mib, 64*mib)
	check(t, "update of nothing", err, engine.IsNoContainer)
	_, err = c.Stats(ctx, id)
	check(t, "stats of nothing", err, engine.IsNoContainer)
	_, err = c.Logs(ctx, id, engine.LogOptions{})
	check(t, "logs of nothing", err, engine.IsNoContainer)
}

func TestDirectories(t *testing.T) {
	d, c := setup(t)
	d.SetDirectories("/srv/a")
	id := create(t, c, engine.Spec{Name: "binds", Image: "app:1", Mounts: []engine.Mount{{Directory: "/srv/a", Target: "/a", ReadOnly: true}, {Directory: "/srv/b/c", Target: "/c", Create: true}}})
	got, _ := d.Container(id)
	m := got.Config.HostConfig.Mounts
	if len(m) != 2 || m[0] != (enginetest.Mount{Type: "bind", Source: "/srv/a", Target: "/a", ReadOnly: true}) ||
		m[1].Type != "bind" || m[1].Source != "/srv/b/c" || m[1].Target != "/c" || m[1].ReadOnly || m[1].BindOptions == nil || !m[1].BindOptions.CreateMountpoint {
		t.Errorf("%+v", m)
	}
	details := inspect(t, c, id)
	// The image has a volume of its own.
	binds := slices.DeleteFunc(slices.Clone(details.Mounts), func(m engine.MountPoint) bool { return m.Type == "volume" })
	if !slices.Equal(binds, []engine.MountPoint{{Type: "bind", Source: "/srv/a", Destination: "/a"}, {Type: "bind", Source: "/srv/b/c", Destination: "/c", RW: true}}) {
		t.Errorf("%+v", details.Mounts)
	}
	d.SetDirectories("/srv")
	if _, err := c.Start(t.Context(), id); err == nil || !strings.Contains(err.Error(), "bind source path does not exist: /srv/a") {
		t.Errorf("a start without the directory: %v", err)
	}
	d.SetDirectories("/srv/a")
	start(t, c, id)
	if all := d.Directories(); !slices.Equal(all, []string{"/srv", "/srv/a", "/srv/b", "/srv/b/c"}) {
		t.Errorf("%q", all)
	}
}

func TestCreateRefusals(t *testing.T) {
	_, c := setup(t)
	create(t, c, engine.Spec{Name: "taken"})
	for what, test := range map[string]struct {
		spec engine.Spec
		is   func(error) bool
		say  string
	}{
		"name taken":        {engine.Spec{Name: "taken", Image: "app:1"}, engine.IsConflict, "already in use"},
		"no image":          {engine.Spec{Name: "new", Image: "other:1"}, engine.IsNotFound, "No such image: other:1"},
		"path as a name":    {engine.Spec{Name: "../x", Image: "app:1"}, nil, "not a name"},
		"ID as a name":      {engine.Spec{Name: "abc", Image: "app:1"}, nil, "beginning of another one's ID"},
		"nameless variable": {engine.Spec{Name: "new", Image: "app:1", Env: []string{"A=1", "=geheim"}}, nil, "variable 2"},
		"mount of nothing":  {engine.Spec{Name: "new", Image: "app:1", Mounts: []engine.Mount{{Target: "/x"}}}, nil, "names no volume and no directory"},
		"both":              {engine.Spec{Name: "new", Image: "app:1", Mounts: []engine.Mount{{Volume: "vol", Directory: "/srv/a", Target: "/x"}}}, nil, "a volume and a directory"},
		"subpath of a bind": {engine.Spec{Name: "new", Image: "app:1", Mounts: []engine.Mount{{Directory: "/srv", Target: "/x", Subpath: "y"}}}, nil, "subpath of a directory"},
		"create a volume":   {engine.Spec{Name: "new", Image: "app:1", Mounts: []engine.Mount{{Volume: "vol", Target: "/x", Create: true}}}, nil, "creates a volume"},
		"missing directory": {engine.Spec{Name: "new", Image: "app:1", Mounts: []engine.Mount{{Directory: "/srv/a", Target: "/x"}}}, nil, "bind source path does not exist: /srv/a"},
		"policy":            {engine.Spec{Name: "new", Image: "app:1", Restart: engine.RestartPolicy{Name: "always", MaximumRetryCount: 1}}, nil, "400"},
		"subpath outside":   {engine.Spec{Name: "new", Image: "app:1", Mounts: []engine.Mount{{Volume: "vol", Target: "/x", Subpath: "../y"}}}, nil, "400"},
	} {
		_, _, err := c.Create(t.Context(), test.spec)
		if err == nil || test.is != nil && !test.is(err) || !strings.Contains(err.Error(), test.say) || strings.Contains(err.Error(), "geheim") {
			t.Errorf("%s: %v", what, err)
		}
	}
	for _, id := range []string{"", ".", "..", "a/b", "abcdef012345", "a?b"} {
		if err := c.Remove(t.Context(), id, engine.Removal{Force: true}); err == nil {
			t.Errorf("%q is taken for a container", id)
		}
	}
}

func TestSecretsStayOutOfErrors(t *testing.T) {
	d, c := setup(t)
	d.Fail("POST", "/containers/create", 500, `cannot use "hun\"ter22" nor hun"ter22`)
	_, _, err := c.Create(t.Context(), engine.Spec{Name: "new", Image: "app:1", Env: []string{`PASSWORD=hun"ter22`}})
	if err == nil || strings.Contains(err.Error(), "ter22") || !strings.Contains(err.Error(), "***") {
		t.Error(err)
	}
	login := &engine.Login{Username: "robot", Password: "s3cret/+"}
	d.FailPull("app:2", "robot with s3cret/+ is not known at registry.example/robot/app")
	err = c.Pull(t.Context(), "app:2", login, nil)
	if err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "robot with") || !strings.Contains(err.Error(), "/robot/app") {
		t.Error(err)
	}
	if printed := fmt.Sprintf("%v %+v %#v", *login, login, *login); strings.Contains(printed, "s3cret") {
		t.Error(printed)
	}
}

func TestList(t *testing.T) {
	d, c := setup(t)
	ctx := t.Context()
	if all, err := c.Containers(ctx); err != nil || len(all) != 0 {
		t.Errorf("%v, %v", all, err)
	}
	a := create(t, c, engine.Spec{Name: "one", Labels: map[string]string{"id": "1", "of": "x"}})
	create(t, c, engine.Spec{Name: "two", Labels: map[string]string{"id": "2"}})
	create(t, c, engine.Spec{Name: "foreign"})
	start(t, c, a)
	for _, test := range []struct {
		labels []string
		want   []string
	}{{nil, []string{"foreign", "one", "two"}}, {[]string{"id"}, []string{"one", "two"}}, {[]string{"id=1"}, []string{"one"}}, {[]string{"id", "of=x"}, []string{"one"}}, {[]string{"id=1", "of=y"}, nil}} {
		list, err := c.Containers(ctx, test.labels...)
		var names []string
		for _, l := range list {
			names = append(names, l.Names...)
			if l.Names[0] == "one" && (l.ID != a || l.State != engine.StateRunning || l.Image != "app:1" || l.Labels["of"] != "x" || l.Created.IsZero()) {
				t.Errorf("%+v", l)
			}
		}
		slices.Sort(names)
		if err != nil || !slices.Equal(names, test.want) {
			t.Errorf("%v: %v, %v", test.labels, names, err)
		}
	}
	d.Vanish("one")
	if list, _ := c.Containers(ctx, "id"); len(list) != 1 {
		t.Errorf("%v", list)
	}
}

func TestVolumesAndNetworks(t *testing.T) {
	d, c := setup(t)
	ctx := t.Context()
	if v, err := c.CreateVolume(ctx, "work", map[string]string{"id": "7"}); err != nil || v.Name != "work" || v.Labels["id"] != "7" || v.CreatedAt.IsZero() {
		t.Errorf("%+v, %v", v, err)
	}
	if v, err := c.CreateVolume(ctx, "work", map[string]string{"id": "8"}); err != nil || v.Labels["id"] != "7" {
		t.Errorf("a second one of the same name: %+v, %v", v, err)
	}
	_, _ = c.CreateVolume(ctx, "cafe", nil) // could be the beginning of an ID, but volumes have none
	if v, err := c.Volumes(ctx, "id=7"); err != nil || len(v) != 1 || v[0].Name != "work" {
		t.Errorf("%+v, %v", v, err)
	}
	if v, err := c.Volumes(ctx, "id=9"); err != nil || len(v) != 0 {
		t.Errorf("%+v, %v", v, err)
	}
	if v, err := c.Volume(ctx, "cafe"); err != nil || v.Name != "cafe" {
		t.Errorf("%+v, %v", v, err)
	}
	_, err := c.Volume(ctx, "nothing")
	check(t, "no volume", err, engine.IsNotFound)

	_, err = c.Network(ctx, "nodes")
	check(t, "no network", err, engine.IsNotFound)
	spec := engine.NetworkSpec{Name: "nodes", Options: map[string]string{"com.docker.network.bridge.enable_icc": "false"}, Labels: map[string]string{"id": "n"}}
	id, err := c.CreateNetwork(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := c.Network(ctx, "nodes"); err != nil || n.ID != id || n.Driver != "bridge" || !maps.Equal(n.Options, spec.Options) || n.Labels["id"] != "n" {
		t.Errorf("%+v, %v", n, err)
	}
	_, err = c.Network(ctx, id[:12])
	check(t, "the beginning of an ID", err, engine.IsNotFound)
	_, err = c.CreateNetwork(ctx, spec)
	check(t, "a second network", err, engine.IsConflict)

	one := create(t, c, engine.Spec{Name: "one", NetworkMode: "nodes"})
	d.RemoveNetwork("nodes")
	_, err = c.Start(ctx, one)
	check(t, "start without its network", err, engine.IsNotFound)
}

func TestVolumeSizes(t *testing.T) {
	for _, api := range []string{"1.45", "1.51", "1.52", "1.60"} {
		t.Run(api, func(t *testing.T) {
			d, c := setup(t, enginetest.WithVersion("x", api))
			_, _ = c.CreateVolume(t.Context(), "empty", nil)
			create(t, c, engine.Spec{Name: "one", Image: "app:1", Mounts: []engine.Mount{{Volume: "full", Target: "/cache"}}})
			d.SetVolume("full", 4711)
			d.SetVolume("empty", -1)
			sizes, err := c.VolumeSizes(t.Context())
			if err != nil || len(sizes) != 2 || sizes[0].Name != "empty" || sizes[0].Bytes != -1 || sizes[1].Bytes != 4711 || sizes[1].Containers != 1 {
				t.Errorf("%+v, %v", sizes, err)
			}
		})
	}
}

func TestStats(t *testing.T) {
	d, c := setup(t)
	id := create(t, c, engine.Spec{Name: "one", Memory: 64 * mib, MemorySwap: 64 * mib})
	if s, err := c.Stats(t.Context(), id); err != nil || s.Measured {
		t.Errorf("not running: %+v, %v", s, err)
	}
	start(t, c, id)
	d.SetMemory(id, 50*mib, 20*mib)
	if s, err := c.Stats(t.Context(), id); err != nil || !s.Measured || s.MemoryUsed != 30*mib || s.MemoryLimit != 64*mib || s.At.IsZero() {
		t.Errorf("%+v, %v", s, err)
	}
}

func TestPull(t *testing.T) {
	d, c := setup(t)
	ctx := t.Context()
	_, err := c.Image(ctx, "registry.example:5000/team/app")
	check(t, "no image", err, engine.IsNotFound)
	check(t, "not in the registry", c.Pull(ctx, "registry.example:5000/team/app", nil, nil), engine.IsNotFound)

	login := enginetest.Login{Username: "robot", Password: "ä?>secret"}
	digest := d.Publish("registry.example:5000/team/app", enginetest.Image{Layers: []int64{1000, 500}, Login: &login})
	check(t, "without a login", c.Pull(ctx, "registry.example:5000/team/app", nil, nil), engine.IsNotFound)
	if _, given := d.PulledWith("registry.example:5000/team/app"); given {
		t.Error("a login was sent")
	}
	var seen []engine.Progress
	if err := c.Pull(ctx, "registry.example:5000/team/app", &engine.Login{Username: "robot", Password: "ä?>secret"}, func(p engine.Progress) { seen = append(seen, p) }); err != nil {
		t.Fatal(err)
	}
	if len(seen) < 4 || seen[len(seen)-1] != (engine.Progress{Layers: 2, LayersDone: 2, Bytes: 1500, BytesDone: 1500}) || !slices.Contains(seen, engine.Progress{Layers: 2, Bytes: 1000, BytesDone: 500}) {
		t.Errorf("progress %+v", seen)
	}
	image, err := c.Image(ctx, "registry.example:5000/team/app")
	if err != nil || image.Digest("registry.example:5000/team/app:latest") != digest || image.Architecture != "amd64" {
		t.Errorf("%+v, %v", image, err)
	}

	byDigest := d.Publish("other:3", enginetest.Image{})
	if err := c.Pull(ctx, "other:9@"+byDigest, nil, nil); err != nil {
		t.Error(err)
	}
	if _, err := c.Image(ctx, "other@"+byDigest); err != nil {
		t.Error(err)
	}
	if _, err := c.Image(ctx, "other:3"); !engine.IsNotFound(err) {
		t.Errorf("a pull by digest makes no tag: %v", err)
	}

	d.FailPull("app:2", "toomanyrequests: slow down")
	err = c.Pull(ctx, "app:2", nil, nil)
	var e *engine.Error
	if !errors.As(err, &e) || e.Status != 200 || e.Message != "toomanyrequests: slow down" {
		t.Errorf("a failure in the stream: %v", err)
	}
}

func TestPullHeld(t *testing.T) {
	d, c := setup(t)
	d.Publish("app:2", enginetest.Image{})
	release := d.HoldPull("app:2")

	c.PullSilence = 30 * time.Millisecond
	check(t, "a pull that hangs", c.Pull(t.Context(), "app:2", nil, nil), engine.IsTimeout)

	other := engine.New(d.Socket)
	ctx, cancel := context.WithCancel(t.Context())
	err := other.Pull(ctx, "app:2", nil, func(engine.Progress) { cancel() })
	if !errors.Is(err, context.Canceled) || engine.IsTimeout(err) || engine.IsUnreachable(err) {
		t.Errorf("a pull that is given up: %v", err)
	}

	broke := make(chan error, 1)
	begun := make(chan bool, 10)
	go func() { broke <- other.Pull(t.Context(), "app:2", nil, func(engine.Progress) { begun <- true }) }()
	<-begun
	d.Restart()
	check(t, "a pull while Docker ends", <-broke, engine.IsUnreachable)

	done := make(chan error, 1)
	go func() { done <- other.Pull(t.Context(), "app:2", nil, nil) }()
	release()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestEvents(t *testing.T) {
	d, c := setup(t)
	begin := time.Now().Add(-time.Second)
	_, _ = c.CreateVolume(t.Context(), "before", nil)
	all, err := c.Events(t.Context(), engine.EventFilter{Types: []string{"container", "volume", "daemon"}, Since: begin})
	if err != nil {
		t.Fatal(err)
	}
	defer all.Close()
	mine, err := c.Events(t.Context(), engine.EventFilter{Labels: []string{"id"}, Actions: []string{"create", "die", "health_status"}})
	if err != nil {
		t.Fatal(err)
	}
	defer mine.Close()
	d.WaitListening(2)

	id := create(t, c, engine.Spec{Name: "one", Labels: map[string]string{"id": "1"}})
	create(t, c, engine.Spec{Name: "foreign"})
	start(t, c, id)
	d.SetHealth(id, "unhealthy")
	d.Exit(id, 3)
	d.ReloadConfig()

	for _, want := range []string{"create ", "health_status unhealthy", "die "} {
		e, err := mine.Next()
		if err != nil || e.Action+" "+e.Detail != want || e.ID != id || e.Attributes["id"] != "1" || e.Attributes["name"] != "one" || e.At.Before(begin) {
			t.Errorf("%+v, %v; not %q", e, err, want)
		}
		if e.Action == "die" && e.Attributes["exitCode"] != "3" {
			t.Errorf("%+v", e)
		}
	}
	var seen []string
	for len(seen) == 0 || seen[len(seen)-1] != "daemon reload" {
		e, err := all.Next()
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, e.Type+" "+e.Action)
	}
	if seen[0] != "volume create" || !slices.Contains(seen, "container start") {
		t.Errorf("%v", seen)
	}

	d.Shutdown()
	for err = nil; err == nil; {
		_, err = mine.Next()
	}
	check(t, "Docker ended", err, engine.IsUnreachable)
}

func TestEventsEndWithTheContext(t *testing.T) {
	d, c := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	s, err := c.Events(ctx, engine.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	d.WaitListening(1)
	cancel()
	if _, err := s.Next(); !errors.Is(err, context.Canceled) || engine.IsUnreachable(err) {
		t.Errorf("%v", err)
	}
	s, _ = c.Events(t.Context(), engine.EventFilter{})
	go s.Close()
	if _, err := s.Next(); err == nil {
		t.Error("an event of a closed stream")
	}
}

func TestLogs(t *testing.T) {
	d, c := setup(t)
	ctx := t.Context()
	id := create(t, c, engine.Spec{Name: "one"})
	at := time.Date(2026, 12, 26, 10, 0, 0, 120, time.UTC)
	d.Write(id, at, "stdout", "first\n")
	d.Write(id, at, "stderr", "same time\n")
	d.Write(id, at.Add(1), "stdout", "\n")
	d.Write(id, at.Add(2), "stdout", strings.Repeat("x", 3*engine.MaxLine)+"\n")
	d.Write(id, at.Add(3), "stdout", strings.Repeat("y", engine.MaxLine)+"\n")
	d.Write(id, at.Add(4), "stdout", "no end")
	d.Write(id, at.Add(5), "stdout", "next run\n")
	d.Write(id, at.Add(6), "stdout", "last, no end")

	for _, tty := range []bool{false, true} {
		d.SetTTY(id, tty)
		got, err := c.Logs(ctx, id, engine.LogOptions{Timestamps: true})
		if err != nil || got.More || got.Problem != "" {
			t.Fatalf("%v, %v", got.More, err)
		}
		if tty {
			// In one stream a line that has no end runs into the next one.
			if len(got.Lines) != 7 || got.Lines[1].Stream != "stdout" || got.Lines[0].Text != "first" || !got.Lines[3].Cut || len(got.Lines[3].Text) != engine.MaxLine {
				t.Errorf("tty: %d lines", len(got.Lines))
			}
			continue
		}
		var text []string
		for i, l := range got.Lines {
			text = append(text, l.Text)
			if want := at.Add(time.Duration(max(i-1, 0))); !l.At.Equal(want) || (l.Stream == "stderr") != (i == 1) || l.Cut != (i == 3) {
				t.Errorf("line %d: %s %s %v", i, l.At, l.Stream, l.Cut)
			}
		}
		if want := []string{"first", "same time", "", strings.Repeat("x", engine.MaxLine), strings.Repeat("y", engine.MaxLine), "no end", "next run", "last, no end"}; !slices.Equal(text, want) {
			t.Errorf("%.40q", text)
		}
	}

	d.SetTTY(id, false)
	for what, test := range map[string]struct {
		o     engine.LogOptions
		first string
		n     int
		more  bool
	}{
		"limit":           {engine.LogOptions{Timestamps: true, Limit: 2}, "first", 2, true},
		"limit exact":     {engine.LogOptions{Timestamps: true, Since: at.Add(5), Limit: 2}, "next run", 2, false},
		"since is within": {engine.LogOptions{Timestamps: true, Since: at.Add(5)}, "next run", 2, false},
		"until is within": {engine.LogOptions{Timestamps: true, Until: at}, "first", 2, false},
		"tail":            {engine.LogOptions{Timestamps: true, Tail: 1}, "last, no end", 1, false},
		"bytes":           {engine.LogOptions{Timestamps: true, MaxBytes: 6}, "first", 2, true},
		"no timestamps":   {engine.LogOptions{Until: at.Add(1)}, "first", 3, false},
	} {
		got, err := c.Logs(ctx, id, test.o)
		if err != nil || len(got.Lines) != test.n || got.More != test.more || got.Lines[0].Text != test.first || got.Lines[0].At.IsZero() == test.o.Timestamps {
			t.Errorf("%s: %d lines, more %v, %v", what, len(got.Lines), got.More, err)
		}
	}
}

func TestVersions(t *testing.T) {
	d, c := setup(t, enginetest.WithVersion("28.0.0", "1.48"))
	ctx := t.Context()
	if v, err := c.Version(ctx); err != nil || v.Version != "28.0.0" || v.APIVersion != "1.48" || v.Arch != "amd64" {
		t.Errorf("%+v, %v", v, err)
	}
	// Another Docker without the client having noticed: it refuses 1.48.
	d.SetVersion("27.0.0", "1.46")
	if _, err := c.Containers(ctx); err != nil {
		t.Error(err)
	}
	d.SetVersion("29.9.0", "1.60")
	d.Restart()
	if _, err := c.Containers(ctx); err != nil {
		t.Error(err)
	}

	d.SetVersion("25.0.0", "1.44")
	c = engine.New(d.Socket)
	_, _, err := c.Create(ctx, engine.Spec{Name: "sub", Image: "app:1", Mounts: []engine.Mount{{Volume: "vol", Target: "/x", Subpath: "y"}}})
	if err == nil || !strings.Contains(err.Error(), "Docker 26") {
		t.Errorf("a subpath with 1.44: %v", err)
	}
	create(t, c, engine.Spec{Name: "whole", Mounts: []engine.Mount{{Volume: "vol", Target: "/x"}}})

	d.SetVersion("24.0.7", "1.43")
	c = engine.New(d.Socket)
	v, err := c.Version(ctx)
	if err == nil || !strings.Contains(err.Error(), "Docker 24.0.7 speaks API 1.43; 1.44") || engine.IsUnreachable(err) || v.Version != "24.0.7" {
		t.Errorf("too old: %+v, %v", v, err)
	}
	if _, err := c.Containers(ctx); err == nil {
		t.Error("a call to an engine that is too old")
	}
}

func TestInfo(t *testing.T) {
	d, c := setup(t)
	for role, apparmor := range map[string]bool{"none": true, "manager": false, "worker": true} {
		d.SetSwarm(role)
		d.SetAppArmor(apparmor)
		if i, err := c.Info(t.Context()); err != nil || i.SwarmRole() != role || i.AppArmor() != apparmor || i.ServerVersion != "29.1.0" || i.CgroupVersion != "2" {
			t.Errorf("%+v, %v", i, err)
		}
	}
}

func TestDockerGoesAndComesBack(t *testing.T) {
	d, c := setup(t)
	ctx := t.Context()
	for _, policy := range []string{"no", "on-failure", "unless-stopped", "always"} {
		for _, name := range []string{"runs-", "stopped-"} {
			id := create(t, c, engine.Spec{Name: name + policy, Restart: engine.RestartPolicy{Name: policy}})
			start(t, c, id)
			if name == "stopped-" {
				if _, err := c.Stop(ctx, id, 0); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	first := d.StartedAt()
	d.Crash()
	_, err := c.Containers(ctx)
	check(t, "no socket", err, engine.IsUnreachable)
	d.Up()
	if !d.StartedAt().After(first) {
		t.Error("the daemon did not start again")
	}
	states := func() (running []string) {
		list, err := c.Containers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range list {
			if l.State == engine.StateRunning {
				running = append(running, l.Names[0])
			}
		}
		slices.Sort(running)
		return running
	}
	// Docker starts "always" again even when it was stopped by hand, and on-failure since a stop ends with a code.
	if got, want := states(), []string{"runs-always", "runs-on-failure", "runs-unless-stopped", "stopped-always", "stopped-on-failure"}; !slices.Equal(got, want) {
		t.Errorf("after the reboot %v run", got)
	}
	s := inspect(t, c, "runs-no").State
	if s.ExitCode != 255 || !s.FinishedAt.After(d.StartedAt()) || !s.StartedAt.Before(d.StartedAt()) {
		t.Errorf("after the reboot: %+v", s)
	}

	start(t, c, inspect(t, c, "runs-no").ID)
	d.Restart()
	if s := inspect(t, c, "runs-no").State; s.ExitCode != 143 || !s.FinishedAt.Before(d.StartedAt()) {
		t.Errorf("after an orderly restart: %+v", s)
	}
}

func TestHang(t *testing.T) {
	d, c := setup(t)
	c.Timeout = 30 * time.Millisecond
	if _, err := c.Version(t.Context()); err != nil {
		t.Fatal(err)
	}
	d.Hang()
	_, err := c.Containers(t.Context())
	check(t, "a Docker that hangs", err, engine.IsTimeout)
	_, err = c.Events(t.Context(), engine.EventFilter{})
	check(t, "events of a Docker that hangs", err, engine.IsTimeout)
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if _, err := c.Containers(ctx); !errors.Is(err, context.DeadlineExceeded) || engine.IsTimeout(err) {
		t.Errorf("the caller's own deadline: %v", err)
	}
	d.Resume()
	c.Timeout = 0
	if _, err := c.Containers(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestUnreachable(t *testing.T) {
	_, err := engine.New(filepath.Join(t.TempDir(), "x")).Version(t.Context())
	check(t, "no socket", err, engine.IsUnreachable)
	if engine.IsUnreachable(nil) || engine.IsNotFound(nil) || engine.IsConflict(errors.New("x")) {
		t.Error("nothing is something")
	}
}

func TestRestartPolicy(t *testing.T) {
	d, c := setup(t)
	id := create(t, c, engine.Spec{Name: "one", Restart: engine.RestartPolicy{Name: "on-failure", MaximumRetryCount: 1}})
	start(t, c, id)
	d.OutOfMemory(id)
	eventually(t, "started again", func() bool {
		s := inspect(t, c, id)
		return s.State.Status == engine.StateRunning && s.RestartCount == 1
	})
	d.OutOfMemory(id)
	if s := inspect(t, c, id).State; s.Status != engine.StateExited || s.ExitCode != 137 || !s.OOMKilled {
		t.Errorf("%+v", s)
	}

	slow, c := setup(t, enginetest.WithRestartDelay(time.Hour))
	id = create(t, c, engine.Spec{Name: "two", Restart: engine.RestartPolicy{Name: "always"}})
	start(t, c, id)
	slow.Exit(id, 0)
	if s := inspect(t, c, id).State; s.Status != engine.StateRestarting || !s.Running {
		t.Errorf("%+v", s)
	}
	check(t, "removing one that restarts", c.Remove(t.Context(), id, engine.Removal{}), engine.IsConflict)
	if stopped, err := c.Stop(t.Context(), id, 0); !stopped || err != nil {
		t.Error(err)
	}
	if s := inspect(t, c, id).State; s.Status != engine.StateExited {
		t.Errorf("%+v", s)
	}
}

func TestSlowStopAndRemoval(t *testing.T) {
	d, c := setup(t)
	id := create(t, c, engine.Spec{Name: "one"})
	start(t, c, id)
	d.SlowStop(id, time.Hour)
	if _, err := c.Stop(t.Context(), id, 0); err != nil {
		t.Error(err)
	}
	if code := inspect(t, c, id).State.ExitCode; code != 137 {
		t.Errorf("code %d of one that was killed", code)
	}
	release := d.HoldRemoval(id)
	done := make(chan error, 1)
	go func() { done <- c.Remove(t.Context(), id, engine.Removal{}) }()
	eventually(t, "removing", func() bool { return inspect(t, c, id).State.Status == engine.StateRemoving })
	check(t, "a second removal", c.Remove(t.Context(), id, engine.Removal{}), engine.IsRemovalInProgress)
	release()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestClock(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	d, c := setup(t, enginetest.WithClock(func() time.Time { return now }))
	id := create(t, c, engine.Spec{Name: "one"})
	start(t, c, id)
	if s := inspect(t, c, id).State; !s.StartedAt.Equal(now) || !d.StartedAt().Equal(now) {
		t.Errorf("%+v", s)
	}
}

func TestConcurrentUse(t *testing.T) {
	d, c := setup(t)
	var all sync.WaitGroup
	for i := range 20 {
		all.Go(func() {
			ctx, name := t.Context(), fmt.Sprintf("one-%d", i)
			id, _, err := c.Create(ctx, engine.Spec{Name: name, Image: "app:1", Restart: engine.RestartPolicy{Name: "always"}})
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = c.Start(ctx, id)
			d.Log(id, "stdout", "a")
			d.Exit(id, 1)
			_, _ = c.Logs(ctx, id, engine.LogOptions{})
			_, _ = c.Containers(ctx)
			if err := c.Remove(ctx, id, engine.Removal{Force: true, AnonymousVolumes: true}); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	if n := len(d.Containers()) + len(d.VolumeNames()); n != 0 {
		t.Errorf("%d things are left", n)
	}
}

// Skip goes on in the middle of lines with the same time, also when more of them are left out than one reading may have.
func TestLogsSkip(t *testing.T) {
	d, c := setup(t)
	id := create(t, c, engine.Spec{Name: "one"})
	at := time.Unix(1_700_000_000, 5)
	d.Write(id, at.Add(-1), "stdout", "before\n")
	d.Write(id, at, "stderr", strings.Repeat("x", 40<<10)+"\n") // in three pieces
	for i := range 10_500 {
		d.Write(id, at, "stdout", fmt.Sprintf("%d\n", i))
	}
	read := func(since time.Time, skip int) engine.Logs {
		t.Helper()
		l, err := c.Logs(t.Context(), id, engine.LogOptions{Since: since, Skip: skip, Timestamps: true, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	if l := read(at, 1); len(l.Lines) != 2 || l.Lines[0].Text != "0" || l.Lines[1].Text != "1" || !l.More {
		t.Errorf("%+v", l)
	}
	if l := read(at, 10_500); len(l.Lines) != 1 || l.Lines[0].Text != "10499" || l.More {
		t.Errorf("%+v", l)
	}
	if l := read(at, 10_501); len(l.Lines) != 0 {
		t.Errorf("%+v", l)
	}
	// The line at Since is not there any more: nothing of what is there was read before.
	if l := read(at.Add(-2), 1); len(l.Lines) != 2 || l.Lines[0].Text != "before" {
		t.Errorf("%d lines", len(l.Lines))
	}
}
