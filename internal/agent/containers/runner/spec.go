package runner

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/qits-integrations-golib/docker"
)

// The labels of what belongs to this network.
const (
	labelID         = "qits.nodes.id" // this one alone decides
	labelGeneration = "qits.nodes.generation"
	labelConsumer   = "qits.nodes.consumer"
	labelVolume     = "qits.nodes.volume"
	labelSecrets    = "qits.nodes.secrets"
)

func containerName(id string) string { return "nodes-" + id }

// isShared tells by a volume's name in Docker: no shared volume may have a name like those of the containers' own.
func isShared(name string) bool { return !strings.HasPrefix(name, "nodes-") }

// specOf is what a container is created with.
func (r *Runner) specOf(w *control.WantedContainer, network string, secrets map[string]string, apparmor bool) (engine.Spec, error) {
	c := &w.Spec
	no := engine.Spec{}
	out := engine.Spec{
		Name: containerName(w.ID), Image: c.Image, Entrypoint: c.Entrypoint, Cmd: c.Command, User: c.User, WorkingDir: c.WorkingDirectory,
		Labels: map[string]string{labelID: w.ID, labelGeneration: strconv.FormatInt(w.Generation, 10), labelConsumer: w.Consumer,
			labelSecrets: strings.Join(w.SecretNames, ",")}, // also without any: what lacks the label is not of this agent
		StopTimeout: c.StopTimeoutSeconds, Memory: bytesOf(w), MemorySwap: withSwap(w), NetworkMode: c.Network, GroupAdd: slices.Clone(c.Groups),
		Restart: engine.RestartPolicy{Name: c.Restart.Policy}, Init: &c.Init, ShmSize: c.SharedMemoryMb << 20,
	}
	if out.NetworkMode == "" {
		out.NetworkMode = network
	}
	if c.Restart.Policy == "on-failure" { // Docker refuses a number for the others
		out.Restart.MaximumRetryCount = c.Restart.MaximumRetries
	}
	env := maps.Clone(c.Environment)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, secrets)
	for _, name := range slices.Sorted(maps.Keys(env)) {
		out.Env = append(out.Env, name+"="+env[name])
	}
	for _, m := range slices.Concat(c.Volumes, c.SharedVolumes) {
		one := engine.Mount{Volume: m.DockerName, Target: m.Path, ReadOnly: m.ReadOnly}
		if m.Subpath != nil {
			one.Subpath = *m.Subpath
		}
		out.Mounts = append(out.Mounts, one)
	}
	for _, d := range c.Directories {
		// Managed and cache-tagged directories are created/verified by the agent with O_NOFOLLOW and initial ownership.
		createMountpoint := d.Create && !d.Managed && !d.Cache
		out.Mounts = append(out.Mounts, engine.Mount{Directory: d.Source, Target: d.Path, ReadOnly: d.ReadOnly, Create: createMountpoint})
	}
	for _, m := range c.Tmpfs {
		out.Tmpfs = append(out.Tmpfs, engine.Tmpfs{Target: m.Path, Size: m.SizeMb << 20})
	}
	for _, path := range c.Devices {
		if path == kvm {
			group, ok := r.o.Device(path)
			if !ok {
				return no, errors.New("this node has no /dev/kvm")
			}
			if text := strconv.Itoa(group); !slices.Contains(out.GroupAdd, text) {
				out.GroupAdd = append(out.GroupAdd, text)
			}
		}
		out.Devices = append(out.Devices, engine.Device{PathOnHost: path, PathInContainer: path, CgroupPermissions: "rwm"})
	}
	if c.DropCapabilities {
		out.CapDrop = []string{"ALL"}
	}
	if c.NoNewPrivileges {
		out.SecurityOpt = append(out.SecurityOpt, "no-new-privileges")
	}
	if c.ImageBuilds {
		if err := allowBuilds(&out, apparmor, c.ProcessSandbox); err != nil {
			return no, err
		}
	}
	return out, nil
}

// allowBuilds is what rootless BuildKit needs, as the runner of the leases gives it. sandbox is for its process sandbox: each build step in a PID namespace
// with a /proc of its own. The kernel lets nobody without rights on the machine mount one while a part of the /proc that they see is covered.
func allowBuilds(s *engine.Spec, apparmor, sandbox bool) error {
	user, _, _ := strings.Cut(s.User, ":")
	uid, err := strconv.ParseUint(user, 10, 31)
	if err != nil || uid == 0 {
		return fmt.Errorf("a container that builds images needs a user with a number other than 0, not %.40q", s.User)
	}
	s.User = fmt.Sprintf("%d:%d", uid, uid)
	s.CapAdd = []string{"SETGID", "SETUID"}
	profile := docker.SeccompProfile
	if sandbox {
		if profile, err = withPIDNamespaces(profile); err != nil {
			return err
		}
		s.MaskedPaths, s.ReadonlyPaths = slices.Clone(maskedInSys), []string{}
	}
	s.SecurityOpt = append(s.SecurityOpt, "seccomp="+profile)
	if apparmor {
		s.SecurityOpt = append(s.SecurityOpt, "apparmor=unconfined")
	}
	return nil
}

// maskedInSys are those paths that Docker masks which are not in /proc. They stay masked in a container with the process sandbox.
var maskedInSys = []string{"/sys/firmware", "/sys/devices/virtual/powercap"}

// withPIDNamespaces lets clone and unshare make PID namespaces too, and changes nothing else of the profile: its rules for the two refuse the flags
// CLONE_NEWPID and CLONE_NEWNET, and the new ones only the second. setns stays as it is, as only somebody who joins one of another needs it.
func withPIDNamespaces(profile string) (string, error) {
	for _, call := range []string{"clone", "unshare"} {
		rule := `{"names":["` + call + `"],"action":"SCMP_ACT_ALLOW","args":[{"index":0,"value":%d,"valueTwo":0,"op":"SCMP_CMP_MASKED_EQ"}]`
		before, after := fmt.Sprintf(rule, unix.CLONE_NEWPID|unix.CLONE_NEWNET), fmt.Sprintf(rule, unix.CLONE_NEWNET)
		if strings.Count(profile, before) != 1 {
			return "", fmt.Errorf("the seccomp profile for image builds has no rule for %s that can be widened for the process sandbox", call)
		}
		profile = strings.Replace(profile, before, after, 1)
	}
	return profile, nil
}
