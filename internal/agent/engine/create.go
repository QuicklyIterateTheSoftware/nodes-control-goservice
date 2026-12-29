package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Spec is what a container is created with. Fields that are empty are the image's or Docker's defaults.
type Spec struct {
	// Name is required.
	Name string
	// Image has to be there already: 404 otherwise.
	Image string
	// Entrypoint takes the place of the image's, and then the image's Cmd does not count either.
	Entrypoint, Cmd []string
	// Env is NAME=value. Values of 4 bytes and more are kept out of errors.
	Env        []string
	User       string
	Labels     map[string]string
	WorkingDir string
	// StopTimeout is in seconds, for stops that name none, such as at the machine's shutdown; nil is 10.
	StopTimeout *int

	// Memory and MemorySwap are in bytes; MemorySwap is both together, so the same number means no swap.
	Memory, MemorySwap int64
	// NetworkMode is the name of a network, bridge, host or none. One that is missing is found out only at the start.
	NetworkMode string
	Mounts      []Mount
	// Tmpfs are directories in memory.
	Tmpfs   []Tmpfs
	Devices []Device
	// GroupAdd are names or numbers.
	GroupAdd []string
	Restart  RestartPolicy
	// Init puts a small init before the program; nil is the daemon's default.
	Init *bool
	// ShmSize is in bytes.
	ShmSize         int64
	CapDrop, CapAdd []string
	// SecurityOpt are like no-new-privileges, apparmor=unconfined and seccomp=<the profile's JSON>, not its path.
	SecurityOpt []string
	// MaskedPaths are not to be seen in it, and ReadonlyPaths not to be written, in the place of Docker's own lists. nil leaves those, and empty is none.
	MaskedPaths, ReadonlyPaths []string
	// ReadOnly is for the image's files, not for the mounts.
	ReadOnly bool
	// Log is where its output goes; nil is the daemon's default.
	Log *LogConfig
	// Interactive terminal fields for ephemeral containers such as glances.
	TTY, OpenStdin, AttachStdin, AttachStdout, AttachStderr bool
	PidMode                                                 string
	AutoRemove                                              bool
	Binds                                                   []string
}

// LogConfig is a driver and its options, such as json-file with max-size and max-file.
type LogConfig struct {
	Type   string
	Config map[string]string
}

// String leaves out everything that could be a secret.
func (s Spec) String() string { return fmt.Sprintf("container %s of %s", s.Name, s.Image) }

// GoString too.
func (s Spec) GoString() string { return s.String() }

// Mount is a volume or a directory of the machine in a container. Exactly one of Volume and Directory is set.
type Mount struct {
	// Volume is its name. Docker makes the volume when it is missing, without labels: make it before.
	Volume string
	// Directory is an absolute path on the machine. A missing one is a 400, at the start too, unless Create is set: Docker makes it then.
	Directory string
	Create    bool
	// Target is an absolute path in the container.
	Target   string
	ReadOnly bool
	// Subpath is a relative path in the volume, which has to be there at the start: 404 otherwise. It needs API 1.45 (Docker 26).
	Subpath string
	// NoCopy leaves an empty volume empty. Else Docker fills it from the image, with the owner and the mode that the directory has there.
	NoCopy bool
}

// Tmpfs is a directory in memory that every user can write to and run programs from. Set-user-ID bits and device files do nothing in it.
type Tmpfs struct {
	Target string
	Size   int64 // bytes
}

// Device is one of the machine's.
type Device struct {
	PathOnHost, PathInContainer string
	// CgroupPermissions is "rwm" or less.
	CgroupPermissions string
}

// RestartPolicy says when Docker starts a container again by itself.
type RestartPolicy struct {
	// Name is no, on-failure, unless-stopped or always.
	Name string
	// MaximumRetryCount is only for on-failure; 0 is without end.
	MaximumRetryCount int
}

// secretValues are those of the environment that can be taken out of a text without ruining it.
func (s Spec) secretValues() []string {
	var out []string
	for _, e := range s.Env {
		if _, v, _ := strings.Cut(e, "="); len(v) >= 4 {
			out = append(out, v)
		}
	}
	return out
}

type volumeOptions struct {
	Subpath string `json:",omitempty"`
	NoCopy  bool   `json:",omitempty"`
}

type bindOptions struct {
	CreateMountpoint bool
}

type mountBody struct {
	Type, Source, Target string
	ReadOnly             bool           `json:",omitempty"`
	VolumeOptions        *volumeOptions `json:",omitempty"`
	BindOptions          *bindOptions   `json:",omitempty"`
}

type hostConfig struct {
	Memory        int64          `json:",omitempty"`
	MemorySwap    int64          `json:",omitempty"`
	NetworkMode   string         `json:",omitempty"`
	Mounts        []mountBody    `json:",omitempty"`
	Devices       []Device       `json:",omitempty"`
	GroupAdd      []string       `json:",omitempty"`
	RestartPolicy *RestartPolicy `json:",omitempty"`
	Init          *bool          `json:",omitempty"`
	ShmSize       int64          `json:",omitempty"`
	CapDrop       []string       `json:",omitempty"`
	CapAdd        []string       `json:",omitempty"`
	SecurityOpt   []string       `json:",omitempty"`
	// Tmpfs has the options of mount by the path. Only here can programs run in one with every Docker: for one in Mounts that needs API 1.46.
	Tmpfs         map[string]string `json:",omitempty"`
	MaskedPaths   []string          `json:",omitzero"`
	ReadonlyPaths []string          `json:",omitzero"`

	ReadonlyRootfs bool       `json:",omitempty"`
	LogConfig      *LogConfig `json:",omitempty"`
	PidMode        string     `json:",omitempty"`
	AutoRemove     bool       `json:",omitempty"`
	Binds          []string   `json:",omitempty"`
}

type createBody struct {
	Image        string
	Entrypoint   []string          `json:",omitempty"`
	Cmd          []string          `json:",omitempty"`
	Env          []string          `json:",omitempty"`
	User         string            `json:",omitempty"`
	Labels       map[string]string `json:",omitempty"`
	WorkingDir   string            `json:",omitempty"`
	StopTimeout  *int              `json:",omitempty"`
	Tty          bool              `json:",omitempty"`
	OpenStdin    bool              `json:",omitempty"`
	AttachStdin  bool              `json:",omitempty"`
	AttachStdout bool              `json:",omitempty"`
	AttachStderr bool              `json:",omitempty"`
	HostConfig   hostConfig
}

func (s Spec) body() createBody {
	host := hostConfig{Memory: s.Memory, MemorySwap: s.MemorySwap, NetworkMode: s.NetworkMode, Devices: s.Devices, GroupAdd: s.GroupAdd,
		Init: s.Init, ShmSize: s.ShmSize, CapDrop: s.CapDrop, CapAdd: s.CapAdd, SecurityOpt: s.SecurityOpt, ReadonlyRootfs: s.ReadOnly, LogConfig: s.Log,
		MaskedPaths: s.MaskedPaths, ReadonlyPaths: s.ReadonlyPaths, PidMode: s.PidMode, AutoRemove: s.AutoRemove, Binds: s.Binds}
	if s.Restart != (RestartPolicy{}) {
		host.RestartPolicy = &s.Restart
	}
	for _, m := range s.Tmpfs {
		if host.Tmpfs == nil {
			host.Tmpfs = map[string]string{}
		}
		host.Tmpfs[m.Target] = fmt.Sprintf("rw,exec,nosuid,nodev,mode=1777,size=%d", m.Size)
	}
	for _, m := range s.Mounts {
		b := mountBody{Type: "volume", Source: m.Volume, Target: m.Target, ReadOnly: m.ReadOnly}
		if m.Subpath != "" || m.NoCopy {
			b.VolumeOptions = &volumeOptions{Subpath: m.Subpath, NoCopy: m.NoCopy}
		}
		// Not HostConfig.Binds: for those Docker makes whatever is missing.
		if m.Directory != "" {
			b.Type, b.Source = "bind", m.Directory
			if m.Create {
				b.BindOptions = &bindOptions{CreateMountpoint: true}
			}
		}
		host.Mounts = append(host.Mounts, b)
	}
	return createBody{Image: s.Image, Entrypoint: s.Entrypoint, Cmd: s.Cmd, Env: s.Env, User: s.User, Labels: s.Labels, WorkingDir: s.WorkingDir,
		StopTimeout: s.StopTimeout, Tty: s.TTY, OpenStdin: s.OpenStdin, AttachStdin: s.AttachStdin, AttachStdout: s.AttachStdout, AttachStderr: s.AttachStderr, HostConfig: host}
}

// Create makes a container, which does not run yet. 409: the name is taken. 404: the image is not there. The warnings are Docker's, for people.
// After a timeout or a broken connection the container may be there all the same: look for it by a label.
func (c *Client) Create(ctx context.Context, spec Spec) (id string, warnings []string, err error) {
	const op = "create container"
	if err := checkName(op, spec.Name); err != nil {
		return "", nil, err
	}
	if err := checkEnvironment(spec.Env); err != nil {
		return "", nil, &Error{Op: op, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeoutCause(ctx, c.within(workTimeout), errTimeout)
	defer cancel()
	for _, m := range spec.Mounts {
		switch {
		case m.Volume == "" && m.Directory == "":
			return "", nil, &Error{Op: op, Message: fmt.Sprintf("the mount at %s names no volume and no directory", m.Target)}
		case m.Volume != "" && m.Directory != "":
			return "", nil, &Error{Op: op, Message: fmt.Sprintf("the mount at %s names a volume and a directory", m.Target)}
		case m.Directory != "" && m.Subpath != "", m.Volume != "" && m.Create:
			return "", nil, &Error{Op: op, Message: fmt.Sprintf("the mount at %s has a subpath of a directory, or creates a volume", m.Target)}
		}
		if m.Subpath == "" {
			continue
		}
		// Docker 25 does not know the field, ignores it, and would mount the whole volume.
		v, err := c.negotiated(ctx)
		if err != nil {
			return "", nil, err
		}
		if v.less(subpaths) {
			return "", nil, &Error{Op: op, Message: fmt.Sprintf("a subpath of a volume needs API %s (Docker 26) or later; this Docker speaks %s", subpaths, v)}
		}
	}
	var out struct {
		ID       string `json:"Id"`
		Warnings []string
	}
	_, err = c.call(ctx, c.within(workTimeout), request{op: op, method: http.MethodPost, path: "/containers/create",
		query: url.Values{"name": {spec.Name}}, body: spec.body(), secrets: hidden{values: spec.secretValues()}}, maxInspect, &out)
	if err == nil && out.ID == "" {
		err = &Error{Op: op, Message: "the answer has no ID"}
	}
	return out.ID, out.Warnings, err
}
