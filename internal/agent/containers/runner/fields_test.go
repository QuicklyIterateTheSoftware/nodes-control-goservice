package runner

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/qits-integrations-golib/docker"
)

// builder has every field that a request had before tmpfs, swap and the process sandbox, but for volumes and directories.
func builder() control.WantedContainer {
	c := wanted(one, 1)
	stop := 42
	c.Spec = control.ContainerSpec{Image: "app:1", Entrypoint: []string{"/x"}, Command: []string{"y"}, WorkingDirectory: "/w", User: "1000", Groups: []string{"5"},
		Environment: map[string]string{"A": "1"}, Devices: []string{"/dev/fuse"}, Restart: control.RestartPolicy{Policy: "unless-stopped"},
		Init: true, SharedMemoryMb: 32, StopTimeoutSeconds: &stop, DropCapabilities: true, ImageBuilds: true}
	return c
}

// The new fields, together with what they build on.
func sandboxed() control.WantedContainer {
	c := builder()
	c.Spec.ProcessSandbox, c.Spec.SwapMb = true, 100
	c.Spec.Tmpfs = []control.Tmpfs{{Path: "/go-tmp", SizeMb: 48}, {Path: "/more", SizeMb: 1}}
	return c
}

func TestTmpfsSwapAndSandbox(t *testing.T) {
	w := newWorld(t)
	w.ask(sandboxed())
	w.reaches(one, control.StateRunning, 1)
	h := w.container(one).Config.HostConfig
	if h.Memory != 64<<20 || h.MemorySwap != 164<<20 || len(h.Mounts) != 0 || len(h.Tmpfs) != 2 ||
		h.Tmpfs["/go-tmp"] != "rw,exec,nosuid,nodev,mode=1777,size=50331648" || h.Tmpfs["/more"] != "rw,exec,nosuid,nodev,mode=1777,size=1048576" {
		t.Errorf("%+v", h)
	}
	// The masks of /proc are gone, and those of /sys are not.
	body := string(w.container(one).Body)
	if !strings.Contains(body, `"MaskedPaths":["/sys/firmware","/sys/devices/virtual/powercap"],"ReadonlyPaths":[]`) { // null would be Docker's own lists
		t.Errorf("%s", body[max(len(body)-500, 0):])
	}
	if !slices.Equal(h.CapAdd, []string{"SETGID", "SETUID"}) || !slices.Equal(h.CapDrop, []string{"ALL"}) || len(h.SecurityOpt) != 2 || h.SecurityOpt[1] != "apparmor=unconfined" ||
		strings.Contains(body, "Privileged") {
		t.Errorf("%+v %+v", h.CapAdd, h.CapDrop)
	}

	// A change of the memory keeps the allowance, and the container.
	id := w.container(one).ID
	for _, mb := range []int64{512, 32} {
		w.change(one, func(c *control.WantedContainer) { c.MemoryMb = mb })
		w.until("the limit is another", func() bool {
			h := w.container(one).Config.HostConfig
			return h.Memory == mb<<20 && h.MemorySwap == (mb+100)<<20
		})
	}
	w.rests()
	if w.container(one).ID != id || problem(w.report(one)) != "" {
		t.Errorf("%+v", w.report(one))
	}
}

// The profile differs from that of imageBuilds in the two rules for new namespaces, and only in the flag for PID namespaces.
func TestTheSeccompProfileOfTheSandbox(t *testing.T) {
	got, err := withPIDNamespaces(docker.SeccompProfile)
	if err != nil {
		t.Fatal(err)
	}
	type rule struct {
		Names  []string
		Action string
		Args   []struct {
			Index           int
			Value, ValueTwo uint64
			Op              string
		}
	}
	var before, after struct{ Syscalls []json.RawMessage }
	if json.Unmarshal([]byte(docker.SeccompProfile), &before) != nil || json.Unmarshal([]byte(got), &after) != nil || len(before.Syscalls) != len(after.Syscalls) {
		t.Fatal("it is another document")
	}
	changed := []string{}
	for i := range before.Syscalls {
		if string(before.Syscalls[i]) == string(after.Syscalls[i]) {
			continue
		}
		var a, b rule
		if json.Unmarshal(before.Syscalls[i], &a) != nil || json.Unmarshal(after.Syscalls[i], &b) != nil || len(b.Args) != 1 {
			t.Fatalf("%s", after.Syscalls[i])
		}
		changed = append(changed, b.Names...)
		const pid, net = 0x20000000, 0x40000000
		if a.Args[0].Value != pid|net || b.Args[0].Value != net || b.Args[0].ValueTwo != 0 || b.Args[0].Op != "SCMP_CMP_MASKED_EQ" || b.Action != "SCMP_ACT_ALLOW" {
			t.Errorf("%s became %s", before.Syscalls[i], after.Syscalls[i])
		}
	}
	if !slices.Equal(changed, []string{"clone", "unshare"}) {
		t.Errorf("changed: %q", changed)
	}
	if _, err := withPIDNamespaces("{}"); err == nil {
		t.Error("another profile is taken as it is")
	}
}

// Docker sets no limit for swap then, with or without swapMb, and only warns. The container runs, and the agent does not try again and again.
func TestAKernelThatCannotLimitSwap(t *testing.T) {
	w := silence(t)
	w.d.NoSwapLimit()
	w.start()
	w.ask(sandboxed())
	w.reaches(one, control.StateRunning, 1)
	id := w.container(one).ID
	w.limitTo(one, 128, 5)
	w.until("the new limit is in force", func() bool { mb, change := w.inForce(one); return mb == 128 && change == 5 })
	w.rests()
	w.later(lookEvery)
	w.rests()
	updates := w.count("POST /containers/" + id + "/update")
	if h := w.container(one).Config.HostConfig; h.Memory != 128<<20 || h.MemorySwap != -1 || problem(w.report(one)) != "" || updates != 1 {
		t.Errorf("%+v, %d updates", h, updates)
	}
}

// Docker gets the same bytes as from an agent of before nodes-70, whose requests these are.
func TestWithoutTheNewFieldsNothingChanges(t *testing.T) {
	w := newWorld(t)
	w.ask(builder())
	w.ask(wanted(two, 1))
	w.reaches(one, control.StateRunning, 1)
	w.reaches(two, control.StateRunning, 1)
	profile, err := json.Marshal("seccomp=" + docker.SeccompProfile)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		one: `{"Image":"app:1","Entrypoint":["/x"],"Cmd":["y"],"Env":["A=1"],"User":"1000:1000","Labels":{"qits.nodes.consumer":"test","qits.nodes.generation":"1","qits.nodes.id":"11111111-0000-4000-8000-000000000001","qits.nodes.secrets":""},"WorkingDir":"/w","StopTimeout":42,"HostConfig":{"Memory":67108864,"MemorySwap":67108864,"NetworkMode":"nodes-containers","Devices":[{"PathOnHost":"/dev/fuse","PathInContainer":"/dev/fuse","CgroupPermissions":"rwm"}],"GroupAdd":["5"],"RestartPolicy":{"Name":"unless-stopped","MaximumRetryCount":0},"Init":true,"ShmSize":33554432,"CapDrop":["ALL"],"CapAdd":["SETGID","SETUID"],"SecurityOpt":["<profile>","apparmor=unconfined"]}}`,
		two: `{"Image":"app:1","Labels":{"qits.nodes.consumer":"test","qits.nodes.generation":"1","qits.nodes.id":"11111111-0000-4000-8000-000000000002","qits.nodes.secrets":""},"StopTimeout":10,"HostConfig":{"Memory":67108864,"MemorySwap":67108864,"NetworkMode":"nodes-containers","RestartPolicy":{"Name":"no","MaximumRetryCount":0},"Init":false}}`,
	} {
		if got := strings.Replace(strings.TrimSpace(string(w.container(id).Body)), string(profile), `"<profile>"`, 1); got != want {
			t.Errorf("sent\n%s\nnot\n%s", got, want)
		}
	}
}
