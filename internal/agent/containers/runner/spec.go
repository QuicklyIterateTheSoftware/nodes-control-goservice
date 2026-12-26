package runner

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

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
		StopTimeout: c.StopTimeoutSeconds, Memory: bytesOf(w), MemorySwap: bytesOf(w), NetworkMode: c.Network, GroupAdd: slices.Clone(c.Groups),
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
		out.Mounts = append(out.Mounts, engine.Mount{Directory: d.Source, Target: d.Path, ReadOnly: d.ReadOnly, Create: d.Create})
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
		if err := allowBuilds(&out, apparmor); err != nil {
			return no, err
		}
	}
	return out, nil
}

// allowBuilds is what rootless BuildKit needs, as the runner of the leases gives it.
func allowBuilds(s *engine.Spec, apparmor bool) error {
	user, _, _ := strings.Cut(s.User, ":")
	uid, err := strconv.ParseUint(user, 10, 31)
	if err != nil || uid == 0 {
		return fmt.Errorf("a container that builds images needs a user with a number other than 0, not %.40q", s.User)
	}
	s.User = fmt.Sprintf("%d:%d", uid, uid)
	s.CapAdd = []string{"SETGID", "SETUID"}
	s.SecurityOpt = append(s.SecurityOpt, "seccomp="+docker.SeccompProfile)
	if apparmor {
		s.SecurityOpt = append(s.SecurityOpt, "apparmor=unconfined")
	}
	return nil
}
