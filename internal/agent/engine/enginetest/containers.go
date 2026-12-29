package enginetest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// Config is what a container was created with, with the names of the API.
type Config struct {
	Image           string
	Entrypoint, Cmd []string
	Env             []string
	User            string
	Labels          map[string]string
	WorkingDir      string
	StopTimeout     *int
	Tty             bool
	OpenStdin       bool
	AttachStdin     bool
	AttachStdout    bool
	AttachStderr    bool
	HostConfig      HostConfig
}

// HostConfig is the part of it that concerns the machine.
type HostConfig struct {
	Memory, MemorySwap int64
	NetworkMode        string
	Mounts             []Mount
	Devices            []engine.Device
	GroupAdd           []string
	RestartPolicy      engine.RestartPolicy
	Init               *bool
	ShmSize            int64
	CapDrop, CapAdd    []string
	SecurityOpt        []string
	Tmpfs              map[string]string // the options by the path
	MaskedPaths        []string          // nil is Docker's own list
	ReadonlyPaths      []string
	ReadonlyRootfs     bool
	LogConfig          engine.LogConfig
	PidMode            string
	AutoRemove         bool
	Binds              []string
}

// Mount is one of its volumes, or a directory of the machine.
type Mount struct {
	Type, Source, Target string
	ReadOnly             bool
	VolumeOptions        *VolumeOptions `json:",omitempty"`
	BindOptions          *BindOptions   `json:",omitempty"`
}

// BindOptions are those of a Mount.
type BindOptions struct {
	CreateMountpoint bool `json:",omitempty"`
}

// VolumeOptions are those of a Mount.
type VolumeOptions struct {
	Subpath string `json:",omitempty"`
	NoCopy  bool   `json:",omitempty"`
}

// Container is one as the tests see it.
type Container struct {
	ID, Name string
	// Config is as it was created, with later changes of the memory. An empty field was not given.
	Config Config
	// Body is the request that made it, as it came.
	Body         []byte
	State        engine.State
	RestartCount int
}

type container struct {
	id, name      string
	created       time.Time
	image         *image
	config        Config
	body          []byte
	state         engine.State
	restartCount  int
	startedBefore bool
	manual        bool // stopped by hand
	runs          int  // which run it is, for what waits
	removing      bool
	anonymous     []Mount
	tty           bool
	stopTakes     time.Duration
	hold          chan struct{} // of the removal
	holdUpdate    chan struct{} // of HoldUpdate
	updating      chan struct{} // closed once the kernel has the last change of the limits
	limit         int64         // the memory limit that the kernel has, 0 for none
	usage, cache  int64
	unwritten     int64         // of the cache
	shared        int64         // of the usage: what is in tmpfs
	holdStats     chan struct{} // of HoldStats
	written       int64         // in its own layer
	processes     [][]string
	log           []entry
	task          bool // of the swarm
	remote        bool // on another node
}

func (c *container) status() string {
	s := c.state
	switch {
	case s.Running && s.Restarting:
		return engine.StateRestarting
	case s.Running:
		return engine.StateRunning
	case c.removing:
		return engine.StateRemoving
	case s.StartedAt.IsZero():
		return engine.StateCreated
	}
	return engine.StateExited
}

// stopped is the end of a run. Docker calls a container unhealthy whose checks have stopped.
func (c *container) stopped(code int, at time.Time) {
	c.runs++
	c.state.Running, c.state.Restarting = false, false
	c.state.ExitCode, c.state.FinishedAt = code, at.UTC()
	if c.state.Health != "" {
		c.state.Health = "unhealthy"
	}
}

// failed is a start that did not work.
func (c *container) failed(err error) {
	c.runs++
	c.state.Running, c.state.Restarting = false, false
	c.state.Error = err.Error()
	if c.state.ExitCode == 0 {
		c.state.ExitCode = 128
	}
}

// wantsRestart is the restart policy.
func (c *container) wantsRestart() bool {
	switch p := c.config.HostConfig.RestartPolicy; p.Name {
	case "always":
		return true
	case "unless-stopped":
		return !c.manual
	case "on-failure":
		return c.state.ExitCode != 0 && (p.MaximumRetryCount == 0 || c.restartCount < p.MaximumRetryCount)
	}
	return false
}

func (c *container) attributes(more ...string) map[string]string {
	out := maps.Clone(c.config.Labels)
	if out == nil {
		out = map[string]string{}
	}
	out["image"], out["name"] = c.config.Image, c.name
	for i := 0; i+1 < len(more); i += 2 {
		out[more[i]] = more[i+1]
	}
	return out
}

func (e *Engine) tell(c *container, action string, more ...string) {
	if c.task {
		e.kick()
	}
	if c.remote {
		return
	}
	e.emit("container", action, c.id, c.attributes(more...))
}

// find is by ID, name, or the beginning of an ID.
func (e *Engine) find(name string) (*container, error) {
	if c := e.containers[name]; c != nil {
		return c, nil
	}
	var found *container
	for _, c := range e.containers {
		if c.name == strings.TrimPrefix(name, "/") {
			return c, nil
		}
	}
	for id, c := range e.containers {
		if strings.HasPrefix(id, name) {
			if found != nil {
				return nil, refuse(400, "multiple IDs found with provided prefix: %s", name)
			}
			found = c
		}
	}
	if found == nil {
		return nil, refuse(404, "No such container: %s", name)
	}
	return found, nil
}

var (
	containerNames = regexp.MustCompile(`^/?[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)
	capabilities   = strings.Fields(`ALL AUDIT_CONTROL AUDIT_READ AUDIT_WRITE BLOCK_SUSPEND BPF CHECKPOINT_RESTORE CHOWN DAC_OVERRIDE DAC_READ_SEARCH
		FOWNER FSETID IPC_LOCK IPC_OWNER KILL LEASE LINUX_IMMUTABLE MAC_ADMIN MAC_OVERRIDE MKNOD NET_ADMIN NET_BIND_SERVICE NET_BROADCAST NET_RAW PERFMON
		SETFCAP SETGID SETPCAP SETUID SYSLOG SYS_ADMIN SYS_BOOT SYS_CHROOT SYS_MODULE SYS_NICE SYS_PACCT SYS_PTRACE SYS_RAWIO SYS_RESOURCE SYS_TIME
		SYS_TTY_CONFIG WAKE_ALARM`)
)

const minMemory = 6 << 20

func checkMemory(memory, swap int64) error {
	switch {
	case memory != 0 && memory < minMemory:
		return refuse(400, "Minimum memory limit allowed is 6MB")
	case memory > 0 && swap > 0 && swap < memory:
		return refuse(400, "Minimum memoryswap limit should be larger than memory limit, see usage")
	case memory == 0 && swap > 0:
		return refuse(400, "You should always set the Memory limit when using Memoryswap limit, see usage")
	}
	return nil
}

// limitSwap is what Docker does on a kernel that cannot limit swap: it says so, and sets no limit. The lock is held.
func (e *Engine) limitSwap(h *HostConfig) (warnings []string) {
	if !e.noSwapLimit || h.Memory == 0 || h.MemorySwap == -1 {
		return []string{}
	}
	h.MemorySwap = -1
	return []string{"Your kernel does not support swap limit capabilities or the cgroup is not mounted. Memory limited without swap."}
}

func checkPolicy(p engine.RestartPolicy) error {
	switch p.Name {
	case "always", "unless-stopped", "no":
		if p.MaximumRetryCount != 0 {
			return refuse(400, "invalid restart policy: maximum retry count can only be used with 'on-failure'")
		}
	case "on-failure":
		if p.MaximumRetryCount < 0 {
			return refuse(400, "invalid restart policy: maximum retry count cannot be negative")
		}
	case "":
	default:
		return refuse(400, "invalid restart policy: unknown policy '%s'; use one of 'no', 'always', 'on-failure', or 'unless-stopped'", p.Name)
	}
	return nil
}

func (cfg *Config) check(version, daemon apiVersion) error {
	for _, v := range cfg.Env {
		if name, _, _ := strings.Cut(v, "="); name == "" {
			return refuse(400, "invalid environment variable: %s", v)
		}
	}
	if cfg.WorkingDir != "" && !filepath.IsAbs(cfg.WorkingDir) {
		return refuse(400, "the working directory '%s' is invalid, it needs to be an absolute path", cfg.WorkingDir)
	}
	h := &cfg.HostConfig
	targets := map[string]bool{}
	for i := range h.Mounts {
		m := &h.Mounts[i]
		bad := func(format string, a ...any) error {
			return refuse(400, "invalid mount config for type %q: %s", m.Type, fmt.Sprintf(format, a...))
		}
		switch {
		case m.Type != "volume" && m.Type != "bind":
			return bad("the fake only knows volumes and binds")
		case m.Type == "volume" && m.BindOptions != nil:
			return bad("exactly one options field must be set")
		case m.Type == "bind" && m.VolumeOptions != nil:
			return bad("exactly one options field must be set")
		case m.Type == "bind" && m.Source == "":
			return bad("field Source must not be empty")
		case m.Type == "bind" && !filepath.IsAbs(m.Source):
			return bad("invalid mount path: '%s' mount path must be absolute", m.Source)
		}
		if sub := m.sub(); sub != "" {
			if !daemon.atLeast(45) {
				// Docker 25 ignores what it does not know, and mounts the whole volume.
				m.VolumeOptions = nil
			} else if !version.atLeast(45) {
				return refuse(400, "VolumeOptions.Subpath needs API v1.45 or newer")
			} else if m.Source == "" {
				return bad("must not set Subpath when using anonymous volumes")
			} else if !filepath.IsLocal(sub) {
				return bad("subpath must be a relative path within the volume")
			}
		}
		switch {
		case m.Target == "":
			return bad("field Target must not be empty")
		case filepath.Clean(m.Target) == "/":
			return bad("invalid specification: destination can't be '/'")
		case !filepath.IsAbs(m.Target):
			return bad("invalid mount path: '%s' mount path must be absolute", m.Target)
		case targets[filepath.Clean(m.Target)]:
			return refuse(400, "Duplicate mount point: %s", m.Target)
		}
		targets[filepath.Clean(m.Target)] = true
	}
	for path := range h.Tmpfs {
		switch {
		case filepath.Clean(path) == "/":
			return refuse(400, "invalid specification: destination can't be '/'")
		case !filepath.IsAbs(path):
			return refuse(400, "invalid mount path: '%s' mount path must be absolute", path)
		case targets[filepath.Clean(path)]:
			return refuse(400, "Duplicate mount point: %s", path)
		}
		targets[filepath.Clean(path)] = true
	}
	if err := checkPolicy(h.RestartPolicy); err != nil {
		return err
	}
	for _, c := range slices.Concat(h.CapAdd, h.CapDrop) {
		if !slices.Contains(capabilities, strings.TrimPrefix(strings.ToUpper(c), "CAP_")) {
			return refuse(400, "invalid capability: %q", c)
		}
	}
	if h.ShmSize < 0 {
		return refuse(400, "SHM size can not be less than 0")
	}
	return checkMemory(h.Memory, h.MemorySwap)
}

func (m Mount) sub() string {
	if m.VolumeOptions == nil {
		return ""
	}
	return m.VolumeOptions.Subpath
}

func checkSecurity(options []string) error {
	for _, o := range options {
		if o == "no-new-privileges" {
			continue
		}
		name, value, ok := strings.Cut(o, "=")
		if !ok {
			return refuse(500, "invalid --security-opt 1: %q", o)
		}
		_, notBool := strconv.ParseBool(value)
		if !slices.Contains([]string{"label", "apparmor", "seccomp", "no-new-privileges", "writable-cgroups"}, name) ||
			slices.Contains([]string{"no-new-privileges", "writable-cgroups"}, name) && notBool != nil {
			return refuse(500, "invalid --security-opt 2: %q", o)
		}
	}
	return nil
}

func (e *Engine) createContainer(c call) error {
	var cfg Config
	var body bytes.Buffer
	c.r.Body = io.NopCloser(io.TeeReader(c.r.Body, &body))
	if err := readBody(c.r, &cfg); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := cfg.check(c.version, e.api); err != nil {
		return err
	}
	for _, m := range cfg.HostConfig.Mounts {
		if err := e.checkBind(m); err != nil {
			return err
		}
	}
	im := e.findImage(cfg.Image)
	if im == nil {
		return noImage(cfg.Image)
	}
	if len(cfg.Entrypoint)+len(cfg.Cmd)+len(im.Entrypoint)+len(im.Cmd) == 0 {
		return refuse(400, "no command specified")
	}
	id, name := newID(), c.query("name")
	if name == "" {
		name = "nameless_" + id[:12]
	}
	if !containerNames.MatchString(name) {
		return refuse(400, "Invalid container name (%s), only [a-zA-Z0-9][a-zA-Z0-9_.-] are allowed", name)
	}
	name = strings.TrimPrefix(name, "/")
	for _, other := range e.containers {
		if other.name == name {
			return refuse(409, "Conflict. The container name %q is already in use by container %q. You have to remove (or rename) that container to be able to reuse that name.", "/"+name, other.id)
		}
	}
	if err := checkSecurity(cfg.HostConfig.SecurityOpt); err != nil {
		return err
	}
	warnings := e.limitSwap(&cfg.HostConfig)
	one := &container{id: id, name: name, created: e.now().UTC(), image: im, config: cfg, body: body.Bytes(), tty: cfg.Tty}
	covered := map[string]bool{}
	for i, m := range cfg.HostConfig.Mounts {
		covered[filepath.Clean(m.Target)] = true
		if m.Type != "volume" {
			continue
		}
		v, err := e.makeVolume(m.Source, nil)
		if err != nil {
			return err
		}
		if cfg.HostConfig.Mounts[i].Source == "" {
			cfg.HostConfig.Mounts[i].Source = v.name
		}
	}
	for _, path := range im.Volumes {
		if !covered[filepath.Clean(path)] {
			v, _ := e.makeVolume("", nil)
			one.anonymous = append(one.anonymous, Mount{Type: "volume", Source: v.name, Target: path})
		}
	}
	e.containers[id] = one
	e.tell(one, "create")
	answer(c.w, 201, map[string]any{"Id": id, "Warnings": warnings})
	return nil
}

func (c *container) mounts() []Mount { return slices.Concat(c.config.HostConfig.Mounts, c.anonymous) }

// attached is the network of a container, by its name. The ID is there once it was started.
func (e *Engine) attached(c *container) map[string]any {
	name, id := c.networkMode(), ""
	if n := e.findNetwork(name); n != nil {
		name = n.Name
		if c.status() != "created" {
			id = n.ID
		}
	}
	return map[string]any{name: map[string]string{"NetworkID": id}}
}

func (c *container) networkMode() string {
	if m := c.config.HostConfig.NetworkMode; m != "" && m != "default" {
		return m
	}
	return "bridge"
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func (e *Engine) inspectContainer(c call, name string) error {
	e.mu.Lock()
	one, err := e.find(name)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	s, cfg, h := one.state, one.config, one.config.HostConfig
	state := map[string]any{"Status": one.status(), "Running": s.Running, "Paused": false, "Restarting": s.Restarting, "OOMKilled": s.OOMKilled, "Dead": false,
		"Pid": 0, "ExitCode": s.ExitCode, "Error": s.Error, "StartedAt": stamp(s.StartedAt), "FinishedAt": stamp(s.FinishedAt)}
	if s.Running && !s.Restarting {
		state["Pid"] = 4711
	}
	if s.Health != "" {
		state["Health"] = map[string]any{"Status": s.Health, "FailingStreak": 0, "Log": []any{}}
	}
	policy := h.RestartPolicy
	if policy.Name == "" {
		policy.Name = "no"
	}
	entrypoint, cmd := cfg.Entrypoint, cfg.Cmd
	if len(entrypoint) == 0 {
		entrypoint = one.image.Entrypoint
		if len(cmd) == 0 {
			cmd = one.image.Cmd
		}
	}
	mounts := []map[string]any{}
	for _, m := range one.mounts() {
		if m.Type == "bind" {
			mounts = append(mounts, map[string]any{"Type": "bind", "Source": m.Source, "Destination": m.Target, "Mode": "", "RW": !m.ReadOnly, "Propagation": "rprivate"})
			continue
		}
		mounts = append(mounts, map[string]any{"Type": m.Type, "Name": m.Source, "Source": "/var/lib/docker/volumes/" + m.Source + "/_data", "Destination": m.Target,
			"Driver": "local", "Mode": "z", "RW": !m.ReadOnly, "Propagation": ""})
	}
	doc := map[string]any{
		"Id": one.id, "Name": "/" + one.name, "Created": stamp(one.created), "Image": one.image.id, "RestartCount": one.restartCount, "Driver": "overlayfs", "Platform": "linux",
		"State": state, "Mounts": mounts,
		"Config": map[string]any{"Hostname": one.id[:12], "Image": cfg.Image, "Entrypoint": entrypoint, "Cmd": cmd, "Labels": cfg.Labels, "User": cfg.User,
			"Env": slices.Concat(cfg.Env, []string{"PATH=/usr/bin:/bin"}), "WorkingDir": cfg.WorkingDir, "StopTimeout": cfg.StopTimeout, "Tty": one.tty},
		"HostConfig": map[string]any{"Memory": h.Memory, "MemorySwap": h.MemorySwap, "NetworkMode": one.networkMode(), "RestartPolicy": policy, "Mounts": h.Mounts,
			"Devices": h.Devices, "GroupAdd": h.GroupAdd, "Init": h.Init, "ShmSize": h.ShmSize, "CapAdd": h.CapAdd, "CapDrop": h.CapDrop, "SecurityOpt": h.SecurityOpt,
			"Tmpfs": h.Tmpfs, "MaskedPaths": h.MaskedPaths, "ReadonlyPaths": h.ReadonlyPaths,
			"LogConfig": map[string]any{"Type": "json-file", "Config": map[string]string{}}},
		"NetworkSettings": map[string]any{"Networks": map[string]any{one.networkMode(): map[string]any{"NetworkID": ""}}},
	}
	if c.flag("size") {
		doc["SizeRw"], doc["SizeRootFs"] = one.written, one.written+one.image.size()
	}
	raw, _ := json.Marshal(doc) // while the lock is held
	e.mu.Unlock()
	answer(c.w, 200, json.RawMessage(raw))
	return nil
}

func (e *Engine) listContainers(c call) error {
	want, err := c.filters("label")
	if err != nil {
		return err
	}
	e.mu.Lock()
	list := []map[string]any{}
	for _, one := range e.sorted() {
		if !one.state.Running && !c.flag("all") || !labelled(want["label"], one.config.Labels) {
			continue
		}
		status := one.status()
		text := map[string]string{"running": "Up 3 minutes", "created": "Created", "removing": "Removal In Progress",
			"restarting": fmt.Sprintf("Restarting (%d) 1 second ago", one.state.ExitCode), "exited": fmt.Sprintf("Exited (%d) 3 minutes ago", one.state.ExitCode)}[status]
		if status == "running" && one.state.Health != "" {
			text += map[string]string{"starting": " (health: starting)"}[one.state.Health]
			if one.state.Health != "starting" {
				text += " (" + one.state.Health + ")"
			}
		}
		labels := one.config.Labels
		if labels == nil {
			labels = map[string]string{}
		}
		list = append(list, map[string]any{"Id": one.id, "Names": []string{"/" + one.name}, "Image": one.config.Image, "ImageID": one.image.id, "Command": "", "Labels": labels,
			"Created": one.created.Unix(), "State": status, "Status": text, "Ports": []any{}, "HostConfig": map[string]string{"NetworkMode": one.networkMode()}, "NetworkSettings": map[string]any{"Networks": e.attached(one)}})
	}
	e.mu.Unlock()
	answer(c.w, 200, list)
	return nil
}

// sorted has the newest first, as Docker lists them.
func (e *Engine) sorted() []*container {
	return slices.SortedFunc(maps.Values(e.containers), func(a, b *container) int {
		if n := b.created.Compare(a.created); n != 0 {
			return n
		}
		return strings.Compare(a.name, b.name)
	})
}

// run starts a container or says why not, as the daemon does it. The lock is held.
func (e *Engine) run(c *container) error {
	h := c.config.HostConfig
	mode := c.networkMode()
	if e.findNetwork(mode) == nil {
		return refuse(404, "failed to set up container networking: could not find a network matching network mode %s: network %s not found", mode, mode)
	}
	for _, m := range c.mounts() {
		if m.Type == "bind" {
			if err := e.checkBind(m); err != nil {
				return err
			}
			if e.paths[m.Source] == 0 { // it is made only now, not at the create
				e.addPath(m.Source, fs.ModeDir)
			}
			continue
		}
		v := e.volumes[m.Source]
		if v == nil {
			return refuse(404, "get %s: no such volume", m.Source)
		}
		if err := e.mountDirectory(v, c); err != nil {
			return err
		}
		if sub := m.sub(); sub != "" && !v.has(sub) {
			at := "/var/lib/docker/volumes/" + v.name + "/_data"
			return refuse(404, "cannot access path %s/%s: lstat %s/%s: no such file or directory", at, sub, at, sub)
		}
	}
	for _, d := range h.Devices {
		if !e.devices[d.PathOnHost] {
			return refuse(500, "error gathering device information while adding custom device %q: no such file or directory", d.PathOnHost)
		}
	}
	for _, o := range h.SecurityOpt {
		if profile, ok := strings.CutPrefix(o, "seccomp="); ok && profile != "unconfined" && profile != "builtin" && !json.Valid([]byte(profile)) {
			return refuse(500, "Decoding seccomp profile failed: invalid character in JSON")
		}
	}
	at := e.now().UTC()
	if at.Before(e.started) {
		at = e.started
	}
	if !at.After(c.state.FinishedAt) {
		at = c.state.FinishedAt.Add(time.Microsecond)
	}
	c.runs++
	c.startedBefore, c.manual = true, false
	c.limit = h.Memory
	c.state = engine.State{Running: true, StartedAt: at, FinishedAt: c.state.FinishedAt}
	if c.image.HealthCheck {
		c.state.Health = "starting"
	}
	for _, m := range c.mounts() {
		if m.Type != "volume" {
			continue
		}
		e.emit("volume", "mount", m.Source, map[string]string{"container": c.id, "destination": m.Target, "driver": "local", "propagation": "", "read/write": strconv.FormatBool(!m.ReadOnly)})
	}
	e.tell(c, "start")
	if att := e.attaches[c.id]; att != nil {
		select {
		case <-att.started:
		default:
			close(att.started)
		}
	}
	return nil
}

// end is the end of a run that may be followed by a restart. The lock is held.
func (e *Engine) end(c *container, code int, restart bool) {
	at := e.now().UTC()
	if !at.After(c.state.StartedAt) {
		at = c.state.StartedAt.Add(time.Microsecond)
	}
	c.stopped(code, at)
	if restart = restart && c.wantsRestart(); restart {
		c.restartCount++
		c.state.Running, c.state.Restarting = true, true
		run, epoch := c.runs, e.epoch
		time.AfterFunc(e.restarts, func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.epoch != epoch || c.runs != run || !c.state.Restarting || e.containers[c.id] != c {
				return
			}
			if err := e.run(c); err != nil {
				c.failed(err)
			}
		})
	}
	e.tell(c, "die", "exitCode", strconv.Itoa(code), "execDuration", strconv.Itoa(int(at.Sub(c.state.StartedAt).Seconds())))
	for _, m := range c.mounts() {
		if m.Type != "volume" || c.remote {
			continue
		}
		e.emit("volume", "unmount", m.Source, map[string]string{"container": c.id, "driver": "local"})
	}
}

func (e *Engine) startContainer(c call, name string) error {
	if c.r.ContentLength > 7 || c.r.ContentLength == -1 {
		return refuse(400, "starting container with non-empty request body was deprecated since API v1.22 and removed in v1.24")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	one, err := e.find(name)
	if err != nil {
		return err
	}
	if one.state.Running {
		return notModified
	}
	if one.removing {
		return refuse(409, "container is marked for removal and cannot be started")
	}
	if err := e.run(one); err != nil {
		one.failed(err)
		return err
	}
	one.restartCount = 0
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (e *Engine) stopContainer(c call, name string) error {
	timeout := 10
	given := c.query("t")
	if given != "" {
		var err error
		if timeout, err = strconv.Atoi(given); err != nil {
			return refuse(500, "strconv.Atoi: parsing %q: invalid syntax", given)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	one, err := e.find(name)
	if err != nil {
		return err
	}
	if !one.state.Running {
		return notModified
	}
	if given == "" && one.config.StopTimeout != nil {
		timeout = *one.config.StopTimeout
	}
	one.manual = true
	if one.state.Restarting {
		one.stopped(one.state.ExitCode, one.state.FinishedAt)
	} else {
		e.tell(one, "kill", "signal", "15")
		wait, code := one.stopTakes, 143
		if limit := time.Duration(timeout) * time.Second; timeout >= 0 && wait > limit {
			wait, code = limit, 137
		}
		if wait > 0 {
			run, epoch, dead := one.runs, e.epoch, e.served
			e.mu.Unlock()
			// It goes on when the client goes away, but not when the daemon does.
			select {
			case <-time.After(wait):
			case <-dead:
			}
			e.mu.Lock()
			if e.epoch != epoch {
				return refuse(500, "the daemon ended")
			}
			if one.runs != run {
				c.w.WriteHeader(http.StatusNoContent)
				return nil
			}
		}
		if code == 137 {
			e.tell(one, "kill", "signal", "9")
		}
		e.end(one, code, false)
	}
	e.tell(one, "stop")
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (e *Engine) updateContainer(c call, name string) error {
	var body struct {
		Memory, MemorySwap int64
		RestartPolicy      engine.RestartPolicy
	}
	if err := readBody(c.r, &body); err != nil {
		return err
	}
	if err := checkMemory(body.Memory, body.MemorySwap); err != nil {
		return err
	}
	if err := checkPolicy(body.RestartPolicy); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	one, err := e.find(name)
	if err != nil {
		return err
	}
	if one.removing {
		return refuse(500, `Cannot update container %s: container is marked for removal and cannot be "update"`, one.id)
	}
	h := &one.config.HostConfig
	if body.Memory != 0 {
		if body.Memory > h.MemorySwap && body.MemorySwap == 0 {
			return refuse(409, "Cannot update container %s: Memory limit should be smaller than already set memoryswap limit, update the memoryswap at the same time", one.id)
		}
		h.Memory = body.Memory
	}
	if body.MemorySwap != 0 {
		h.MemorySwap = body.MemorySwap
	}
	if body.RestartPolicy.Name != "" {
		h.RestartPolicy = body.RestartPolicy
	}
	warnings := e.limitSwap(h)
	// The kernel gets one change after the other, also those of a caller that is gone.
	hold, before, done, run := one.holdUpdate, one.updating, make(chan struct{}), one.runs
	one.holdUpdate, one.updating = nil, done
	kernel := func() { // the lock is held
		if one.runs == run && one.state.Running && !one.state.Restarting && body.Memory != 0 {
			one.limit = body.Memory
			if one.usage-(one.cache-one.unwritten) > one.limit { // what the kernel cannot take back
				one.state.OOMKilled = true
				e.tell(one, "oom")
				e.end(one, 137, true)
			}
		}
		e.tell(one, "update")
		close(done)
	}
	if hold != nil || before != nil && !closed(before) {
		go func() {
			if before != nil {
				<-before
			}
			if hold != nil {
				<-hold
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			kernel()
		}()
		e.mu.Unlock()
		select {
		case <-done:
		case <-c.r.Context().Done():
		}
		e.mu.Lock()
	} else {
		kernel()
	}
	answer(c.w, 200, map[string]any{"Warnings": warnings})
	return nil
}

func closed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func (e *Engine) removeContainer(c call, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	one, err := e.find(name)
	if err != nil {
		return err
	}
	if one.removing {
		return refuse(409, "removal of container %s is already in progress", name)
	}
	if one.state.Running {
		if !c.flag("force") {
			return refuse(409, "cannot remove container %q: container is %s: stop the container before removing or force remove", name, one.status())
		}
		if one.state.Restarting {
			one.stopped(one.state.ExitCode, one.state.FinishedAt)
		} else {
			e.tell(one, "kill", "signal", "9")
			e.end(one, 137, false)
		}
	}
	one.removing = true
	if hold, dead := one.hold, e.served; hold != nil {
		epoch := e.epoch
		e.mu.Unlock()
		select {
		case <-hold:
		case <-dead:
		}
		e.mu.Lock()
		if e.epoch != epoch {
			one.removing = false
			return refuse(500, "the daemon ended")
		}
	}
	e.drop(one)
	if c.flag("v") {
		for _, m := range one.anonymous {
			if len(e.mounting(m.Source)) == 0 && e.volumes[m.Source] != nil {
				e.dropVolume(m.Source)
			}
		}
	}
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (e *Engine) drop(c *container) {
	c.runs++
	delete(e.containers, c.id)
	e.tell(c, "destroy")
}

func (e *Engine) getStats(c call, name string) error {
	if c.flag("stream") || c.query("stream") == "" || !c.flag("one-shot") {
		return refuse(501, "the fake only takes one sample at once")
	}
	e.mu.Lock()
	one, err := e.find(name)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	if hold := one.holdStats; hold != nil {
		one.holdStats = nil
		e.mu.Unlock()
		select {
		case <-hold:
		case <-c.r.Context().Done():
		}
		e.mu.Lock()
	}
	doc := map[string]any{"id": one.id, "name": "/" + one.name, "os_type": "linux", "read": "0001-01-01T00:00:00Z", "preread": "0001-01-01T00:00:00Z",
		"cpu_stats": map[string]any{"cpu_usage": map[string]any{"total_usage": 0}}, "memory_stats": map[string]any{}, "pids_stats": map[string]any{}}
	if one.state.Running && !one.state.Restarting {
		limit := one.limit
		if limit == 0 {
			limit = 64 << 30
		}
		doc["read"] = stamp(e.now())
		doc["memory_stats"] = map[string]any{"usage": one.usage, "limit": limit,
			"stats": map[string]int64{"anon": one.usage - one.cache - one.shared, "file": one.cache + one.shared, "shmem": one.shared, "inactive_anon": one.usage - one.cache, "active_file": 0, "inactive_file": one.cache, "file_dirty": one.unwritten, "file_writeback": 0}}
	}
	e.mu.Unlock()
	answer(c.w, 200, doc)
	return nil
}

func (e *Engine) renameContainer(c call, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	one, err := e.find(name)
	if err != nil {
		return err
	}
	next := strings.TrimPrefix(c.query("name"), "/")
	if !containerNames.MatchString(next) {
		return refuse(400, "Invalid container name (%s), only [a-zA-Z0-9][a-zA-Z0-9_.-] are allowed", next)
	}
	for _, other := range e.containers {
		if other.name == next {
			if other == one {
				return refuse(400, "Renaming a container with the same name as its current name")
			}
			return refuse(409, "Conflict. The container name %q is already in use by container %q. You have to remove (or rename) that container to be able to reuse that name.", "/"+next, other.id)
		}
	}
	one.name = next
	e.tell(one, "rename")
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

// topContainer gives what SetProcesses has said, whatever columns are asked for.
func (e *Engine) topContainer(c call, name string) error {
	e.mu.Lock()
	one, err := e.find(name)
	var rows [][]string
	if err == nil {
		if rows = slices.Clone(one.processes); !one.state.Running {
			err = refuse(409, "container %s is not running", one.id)
		}
	}
	e.mu.Unlock()
	if err != nil {
		return err
	}
	columns, ok := strings.CutPrefix(c.query("ps_args"), "-eo ")
	if !ok {
		return refuse(500, "the fake knows only -eo")
	}
	titles := strings.Split(strings.ToUpper(columns), ",")
	if rows == nil {
		row := make([]string, len(titles))
		for i := range row {
			row[i] = "1"
		}
		rows = [][]string{row}
	}
	answer(c.w, 200, map[string]any{"Titles": titles, "Processes": rows})
	return nil
}
