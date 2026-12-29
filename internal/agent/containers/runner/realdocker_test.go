package runner

import (
	"archive/tar"
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// TestInAContainer is the program of the containers of TestARealDocker, and no test: it prints what it finds as lines of name=value.
func TestInAContainer(t *testing.T) {
	what := os.Getenv("NODES_PROBE")
	say := func(name string, value any) { fmt.Printf("%s=%v\n", name, value) }
	word := func(err error) string {
		if err == nil {
			return "ok"
		}
		return err.Error()
	}
	run := func(path string, attributes *syscall.SysProcAttr, probe string) (string, error) {
		c := exec.Command(path, "-test.run=^TestInAContainer$")
		c.Env, c.SysProcAttr = append(os.Environ(), "NODES_PROBE="+probe), attributes
		out, err := c.CombinedOutput()
		return string(out), err
	}
	switch what {
	case "":
		t.Skip("docs/trials/fields-trial.sh runs this in containers")
	case "nothing":
	case "tmpfs":
		program, err := os.ReadFile("/probe")
		if err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{"/go-tmp", "/dev/shm"} {
			at := filepath.Join(dir, "program")
			if err = os.WriteFile(at, program, 0o700); err == nil {
				_, err = run(at, nil, "nothing")
			}
			say(dir, word(err))
		}
		var st unix.Statfs_t
		err = unix.Statfs("/go-tmp", &st)
		say("size", int64(st.Blocks)*st.Bsize)
		say("statfs", word(err))
		say("full", word(os.WriteFile("/go-tmp/large", make([]byte, 20<<20), 0o600)))
	case "memory": // uses more than the 64 MiB of the container
		all := make([]byte, 110<<20)
		for i := 0; i < len(all); i += 4096 {
			all[i] = byte(i>>12) | 1
		}
		say("used", len(all))
	case "sandbox":
		_ = os.Mkdir("/go-tmp/proc", 0o755)
		one := []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}}
		out, err := run("/probe", &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNS, UidMappings: one, GidMappings: one}, "step")
		say("clone", word(err))
		fmt.Print(out)
		_, err = run("/probe", &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWNET, UidMappings: one, GidMappings: one}, "nothing")
		say("network", word(err))
		for _, path := range []string{"/proc/sys/kernel/core_pattern", "/proc/sysrq-trigger"} { // opening changes nothing
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			_ = f.Close()
			say(path, word(err))
		}
		all, err := os.ReadDir("/sys/firmware")
		say("firmware", fmt.Sprint(len(all), " ", word(err)))
	case "step":
		err := unix.Mount("proc", "/go-tmp/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
		say("mount", word(err))
		numbers, _ := filepath.Glob("/go-tmp/proc/[0-9]*")
		say("pid", os.Getpid())
		say("processes", len(numbers))
	case "hold": // files in the tmpfs, for the look before a lower limit
		say("held", word(os.WriteFile("/go-tmp/held", make([]byte, 12<<20), 0o600)))
		time.Sleep(time.Hour)
	case "wait":
		time.Sleep(time.Hour)
	}
}

// TestARealDocker shows with a real Docker and its kernel what the tests with enginetest can only claim. docs/trials/fields-trial.sh runs it as root in a virtual
// machine with a swap file; it makes and removes containers and switches the swap of the machine off, so it is for nothing else.
func TestARealDocker(t *testing.T) {
	swap := os.Getenv("NODES_REAL_DOCKER")
	if swap == "" {
		t.Skip("NODES_REAL_DOCKER, the swap file, is not set: see docs/trials/fields-trial.sh")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	command := func(in []byte, name string, args ...string) string {
		t.Helper()
		c := exec.Command(name, args...)
		c.Stdin = bytes.NewReader(in)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %q: %v %s", name, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	var image bytes.Buffer
	files := tar.NewWriter(&image)
	_ = files.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "probe", Mode: 0o755, Size: int64(len(program))})
	_, _ = files.Write(program)
	if err := files.Close(); err != nil {
		t.Fatal(err)
	}
	command(image.Bytes(), "docker", "import", "-", "probe:1")
	d := engine.New("/var/run/docker.sock")
	info, err := d.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Docker %s, cgroup v%s, %q", info.ServerVersion, info.CgroupVersion, info.SecurityOptions)

	number := 0
	start := func(probe string, change func(*control.WantedContainer), more func(*engine.Spec)) string {
		t.Helper()
		number++
		c := wanted(fmt.Sprintf("11111111-0000-4000-8000-%012d", number), 1)
		c.Spec = control.ContainerSpec{Image: "probe:1", Command: []string{"/probe", "-test.run=^TestInAContainer$"}, User: "1001", Environment: map[string]string{"NODES_PROBE": probe},
			Network: "none", Restart: control.RestartPolicy{Policy: "no"}}
		if change != nil {
			change(&c)
		}
		spec, err := (&Runner{}).specOf(&c, "none", nil, info.AppArmor())
		if err != nil {
			t.Fatal(err)
		}
		if more != nil {
			more(&spec)
		}
		id, warnings, err := d.Create(t.Context(), spec)
		if err != nil || len(warnings) > 0 {
			t.Fatalf("%s: %v %q", probe, err, warnings)
		}
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
		if _, err := d.Start(t.Context(), id); err != nil {
			t.Fatalf("%s: %v", probe, err)
		}
		return id
	}
	// finds is what a probe has printed, and its exit code as exit.
	finds := func(probe string, change func(*control.WantedContainer), more func(*engine.Spec)) map[string]string {
		t.Helper()
		id := start(probe, change, more)
		out := map[string]string{"exit": command(nil, "docker", "wait", id)}
		for _, line := range strings.Split(command(nil, "docker", "logs", id), "\n") {
			if name, value, ok := strings.Cut(line, "="); ok {
				out[name] = value
			}
		}
		t.Logf("%s: %q", probe, out)
		return out
	}
	expect := func(got, want map[string]string) {
		t.Helper()
		some := map[string]string{}
		for name := range want {
			some[name] = got[name]
		}
		if !maps.Equal(some, want) {
			t.Errorf("found %q, not %q", some, want)
		}
	}
	withTmpfs := func(c *control.WantedContainer) { c.Spec.Tmpfs = []control.Tmpfs{{Path: "/go-tmp", SizeMb: 16}} }
	builds := func(c *control.WantedContainer) {
		withTmpfs(c)
		c.Spec.ImageBuilds, c.Spec.DropCapabilities, c.Spec.ProcessSandbox = true, true, true
	}

	got := finds("tmpfs", withTmpfs, nil)
	expect(got, map[string]string{"/go-tmp": "ok", "size": strconv.Itoa(16 << 20), "exit": "0", "full": "write /go-tmp/large: no space left on device"})
	if got["/dev/shm"] == "ok" {
		t.Error("programs run in /dev/shm: then nobody needs a tmpfs")
	}

	expect(finds("sandbox", builds, nil), map[string]string{"clone": "ok", "mount": "ok", "pid": "1", "processes": "1", "network": "fork/exec /probe: operation not permitted",
		"/proc/sys/kernel/core_pattern": "open /proc/sys/kernel/core_pattern: permission denied", "/proc/sysrq-trigger": "open /proc/sysrq-trigger: permission denied", "firmware": "0 ok"})
	expect(finds("sandbox", func(c *control.WantedContainer) { builds(c); c.Spec.ProcessSandbox = false }, nil), map[string]string{"clone": "fork/exec /probe: operation not permitted"})
	// What the contract warns of: user 0 of the container, without capabilities.
	root := func(s *engine.Spec) { s.User = "0:0" }
	expect(finds("sandbox", builds, root), map[string]string{"/proc/sys/kernel/core_pattern": "ok", "/proc/sysrq-trigger": "ok"})
	if got := finds("sandbox", func(c *control.WantedContainer) { builds(c); c.Spec.ProcessSandbox = false }, root); got["/proc/sys/kernel/core_pattern"] == "ok" || got["/proc/sysrq-trigger"] == "ok" {
		t.Error("root can write them without the sandbox too")
	}

	allowed := func(c *control.WantedContainer) { c.Spec.SwapMb = 128 }
	expect(finds("memory", allowed, nil), map[string]string{"exit": "0", "used": strconv.Itoa(110 << 20)})
	expect(finds("memory", nil, nil), map[string]string{"exit": "137"})

	limits := func(id string) string {
		t.Helper()
		out := []string{}
		for _, file := range []string{"memory.max", "memory.swap.max"} {
			all, _ := filepath.Glob("/sys/fs/cgroup/*/docker-" + id + ".scope/" + file)
			if len(all) != 1 {
				t.Fatalf("%s of %s: %q", file, id, all)
			}
			raw, _ := os.ReadFile(all[0])
			n, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
			out = append(out, strconv.FormatInt(n>>20, 10))
		}
		return strings.Join(out, "+")
	}
	id := start("wait", allowed, nil)
	for _, mb := range []int64{64, 200, 48} {
		c := wanted(one, 1)
		c.MemoryMb = mb
		allowed(&c)
		if warnings, err := d.UpdateMemory(t.Context(), id, bytesOf(&c), withSwap(&c)); err != nil || len(warnings) > 0 {
			t.Errorf("%d MiB: %v %q", mb, err, warnings)
		}
		if got := limits(id); got != fmt.Sprintf("%d+128", mb) {
			t.Errorf("%d MiB: the kernel has %s", mb, got)
		}
		if is, err := d.Inspect(t.Context(), id); err != nil || !limited(&is, &c) {
			t.Errorf("%d MiB: %d and %d, %v", mb, is.Memory, is.MemorySwap, err)
		}
	}

	measured := func(probe string) (held int64) {
		t.Helper()
		id := start(probe, withTmpfs, nil)
		for range 60 {
			time.Sleep(time.Second)
			st, err := d.Stats(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if held = st.MemoryHeld; probe == "wait" || strings.Contains(command(nil, "docker", "logs", id), "held=ok") {
				break
			}
		}
		return held
	}
	empty, full := measured("wait"), measured("hold")
	t.Logf("held without and with 12 MiB in the tmpfs: %d and %d", empty, full)
	if full < 12<<20 || full < empty+8<<20 {
		t.Error("what is in a tmpfs does not count as held")
	}

	command(nil, "swapoff", swap)
	expect(finds("tmpfs", func(c *control.WantedContainer) { withTmpfs(c); allowed(c) }, nil), map[string]string{"exit": "0"})
	expect(finds("memory", allowed, nil), map[string]string{"exit": "137"})
}
