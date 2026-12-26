package enginetest

import (
	"encoding/json"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// The types here are those of moby's api/types/swarm at v29.1.0, with all their fields, so that what one sends comes back as from the real one. What the fake does nothing
// with is kept as it came.

type serviceSpec struct {
	Name           string `json:",omitempty"`
	Labels         map[string]string
	TaskTemplate   taskSpec
	Mode           serviceMode
	UpdateConfig   *updateConfig `json:",omitempty"`
	RollbackConfig *updateConfig `json:",omitempty"`
	EndpointSpec   *endpointSpec `json:",omitempty"`
}

type serviceMode struct {
	Replicated    *replicated     `json:",omitempty"`
	Global        json.RawMessage `json:",omitempty"`
	ReplicatedJob json.RawMessage `json:",omitempty"`
	GlobalJob     json.RawMessage `json:",omitempty"`
}

type replicated struct {
	Replicas *uint64 `json:",omitempty"`
}

type updateConfig struct {
	Parallelism     uint64
	Delay           time.Duration `json:",omitempty"`
	FailureAction   string        `json:",omitempty"`
	Monitor         time.Duration `json:",omitempty"`
	MaxFailureRatio float32
	Order           string
}

type taskSpec struct {
	ContainerSpec         *containerSpec  `json:",omitempty"`
	PluginSpec            json.RawMessage `json:",omitempty"`
	NetworkAttachmentSpec json.RawMessage `json:",omitempty"`
	Resources             *resources      `json:",omitempty"`
	RestartPolicy         *restartPolicy  `json:",omitempty"`
	Placement             *placement      `json:",omitempty"`
	Networks              []attachment    `json:",omitempty"`
	LogDriver             json.RawMessage `json:",omitempty"`
	ForceUpdate           uint64
	Runtime               string `json:",omitempty"`
}

type containerSpec struct {
	Image           string            `json:",omitempty"`
	Labels          map[string]string `json:",omitempty"`
	Command         []string          `json:",omitempty"`
	Args            []string          `json:",omitempty"`
	Hostname        string            `json:",omitempty"`
	Env             []string          `json:",omitempty"`
	Dir             string            `json:",omitempty"`
	User            string            `json:",omitempty"`
	Groups          []string          `json:",omitempty"`
	Privileges      json.RawMessage   `json:",omitempty"`
	Init            *bool             `json:",omitempty"`
	StopSignal      string            `json:",omitempty"`
	TTY             bool              `json:",omitempty"`
	OpenStdin       bool              `json:",omitempty"`
	ReadOnly        bool              `json:",omitempty"`
	Mounts          []serviceMount    `json:",omitempty"`
	StopGracePeriod *time.Duration    `json:",omitempty"`
	Healthcheck     *healthcheck      `json:",omitempty"`
	Hosts           []string          `json:",omitempty"`
	DNSConfig       *dnsConfig        `json:",omitempty"`
	Secrets         []secretReference `json:",omitempty"`
	Configs         json.RawMessage   `json:",omitempty"`
	Isolation       string            `json:",omitempty"`
	Sysctls         map[string]string `json:",omitempty"`
	CapabilityAdd   []string          `json:",omitempty"`
	CapabilityDrop  []string          `json:",omitempty"`
	Ulimits         json.RawMessage   `json:",omitempty"`
	OomScoreAdj     int64             `json:",omitempty"`
}

type serviceMount struct {
	Type          string          `json:",omitempty"`
	Source        string          `json:",omitempty"`
	Target        string          `json:",omitempty"`
	ReadOnly      bool            `json:",omitempty"`
	Consistency   string          `json:",omitempty"`
	BindOptions   json.RawMessage `json:",omitempty"`
	VolumeOptions json.RawMessage `json:",omitempty"`
	TmpfsOptions  json.RawMessage `json:",omitempty"`
}

type healthcheck struct {
	Test          []string      `json:",omitempty"`
	Interval      time.Duration `json:",omitempty"`
	Timeout       time.Duration `json:",omitempty"`
	StartPeriod   time.Duration `json:",omitempty"`
	StartInterval time.Duration `json:",omitempty"`
	Retries       int           `json:",omitempty"`
}

type dnsConfig struct {
	Nameservers []string `json:",omitempty"`
	Search      []string `json:",omitempty"`
	Options     []string `json:",omitempty"`
}

type secretReference struct {
	File                 *secretFile
	SecretID, SecretName string
}

type secretFile struct {
	Name, UID, GID string
	Mode           uint32
}

type resources struct {
	Limits           *amounts `json:",omitempty"`
	Reservations     *amounts `json:",omitempty"`
	SwapBytes        *int64   `json:",omitempty"`
	MemorySwappiness *int64   // moby's tag for it is damaged, so it is there as null
}

type amounts struct {
	NanoCPUs         int64           `json:",omitempty"`
	MemoryBytes      int64           `json:",omitempty"`
	Pids             int64           `json:",omitempty"`
	GenericResources json.RawMessage `json:",omitempty"`
}

type restartPolicy struct {
	Condition   string         `json:",omitempty"`
	Delay       *time.Duration `json:",omitempty"`
	MaxAttempts *uint64        `json:",omitempty"`
	Window      *time.Duration `json:",omitempty"`
}

type placement struct {
	Constraints []string        `json:",omitempty"`
	Preferences json.RawMessage `json:",omitempty"`
	MaxReplicas uint64          `json:",omitempty"`
	Platforms   json.RawMessage `json:",omitempty"`
}

type attachment struct {
	Target     string            `json:",omitempty"`
	Aliases    []string          `json:",omitempty"`
	DriverOpts map[string]string `json:",omitempty"`
}

type endpointSpec struct {
	Mode  string       `json:",omitempty"`
	Ports []portConfig `json:",omitempty"`
}

type portConfig struct {
	Name          string `json:",omitempty"`
	Protocol      string `json:",omitempty"`
	TargetPort    uint32 `json:",omitempty"`
	PublishedPort uint32 `json:",omitempty"`
	PublishMode   string `json:",omitempty"`
}

func invalid(format string, a ...any) error {
	return refuse(400, "rpc error: code = InvalidArgument desc = "+format, a...)
}

func written(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// clone is a deep copy.
func (s serviceSpec) clone() serviceSpec {
	var out serviceSpec
	_ = json.Unmarshal([]byte(written(s)), &out)
	return out
}

func (t taskSpec) image() string { return t.ContainerSpec.Image }

func (s serviceSpec) replicas() int { return int(*s.Mode.Replicated.Replicas) }

func nothing(raw *json.RawMessage) {
	if string(*raw) == "null" {
		*raw = nil
	}
}

// convert is what the daemon does to a specification on the way into the swarm and out again: it fills in, and refuses what it cannot write there.
func (s *serviceSpec) convert() error {
	if s.Labels == nil {
		s.Labels = map[string]string{}
	}
	t := &s.TaskTemplate
	c := t.ContainerSpec
	if t.Runtime != "" && t.Runtime != "container" {
		return refuse(501, "the fake only knows services with containers")
	}
	if c == nil {
		return refuse(400, "mismatched Runtime and *Spec fields")
	}
	t.Runtime = "container"
	for _, raw := range []*json.RawMessage{&t.PluginSpec, &t.NetworkAttachmentSpec, &t.LogDriver, &c.Privileges, &c.Configs, &c.Ulimits, &s.Mode.Global, &s.Mode.ReplicatedJob, &s.Mode.GlobalJob} {
		nothing(raw)
	}
	if c.Isolation != "hyperv" && c.Isolation != "process" {
		c.Isolation = "default"
	}
	for i := range c.Mounts {
		m := &c.Mounts[i]
		m.Consistency = ""
		nothing(&m.BindOptions)
		nothing(&m.VolumeOptions)
		nothing(&m.TmpfsOptions)
		switch m.Type {
		case "":
			m.Type = "bind"
		case "bind", "volume":
		case "tmpfs", "npipe", "cluster":
			return refuse(501, "the fake only knows volumes and binds")
		default:
			return refuse(400, "invalid MountType: %q", m.Type)
		}
	}
	if c.DNSConfig != nil {
		for i, server := range c.DNSConfig.Nameservers {
			a, err := netip.ParseAddr(server)
			if err != nil {
				return refuse(400, "invalid JSON: ParseAddr(%q): unable to parse IP", server)
			}
			c.DNSConfig.Nameservers[i] = a.String()
		}
	}
	if r := t.RestartPolicy; r != nil {
		switch r.Condition {
		case "":
			r.Condition = "any"
		case "any", "none", "on-failure":
		default:
			return refuse(400, "invalid RestartCondition: %q", r.Condition)
		}
		if r.MaxAttempts == nil {
			r.MaxAttempts = new(uint64)
		}
	}
	for _, u := range []*updateConfig{s.UpdateConfig, s.RollbackConfig} {
		if u == nil {
			continue
		}
		if u.FailureAction == "" {
			u.FailureAction = "pause"
		}
		if u.Order == "" {
			u.Order = "stop-first"
		}
		if !slices.Contains([]string{"pause", "continue", "rollback"}, u.FailureAction) {
			return refuse(400, "unrecognized update failure action %s", u.FailureAction)
		}
		if u.Order != "stop-first" && u.Order != "start-first" {
			return refuse(400, "unrecognized update order %s", u.Order)
		}
	}
	if p := s.EndpointSpec; p != nil {
		switch p.Mode {
		case "":
			p.Mode = "vip"
		case "vip", "dnsrr":
		default:
			return refuse(400, "invalid resolution mode: %q", p.Mode)
		}
		for i := range p.Ports {
			one := &p.Ports[i]
			// The daemon takes what it does not know for the default. The fake says so.
			if !slices.Contains([]string{"", "tcp", "udp", "sctp"}, one.Protocol) || !slices.Contains([]string{"", "ingress", "host"}, one.PublishMode) {
				return refuse(400, "the fake: Docker would take the port %q %q for tcp and ingress", one.Protocol, one.PublishMode)
			}
			if one.Protocol == "" {
				one.Protocol = "tcp"
			}
			if one.PublishMode == "" {
				one.PublishMode = "ingress"
			}
		}
	}
	if len(s.Mode.Global)+len(s.Mode.ReplicatedJob)+len(s.Mode.GlobalJob) > 0 {
		return refuse(501, "the fake only knows replicated services")
	}
	if s.Mode.Replicated == nil {
		s.Mode.Replicated = &replicated{}
	}
	if s.Mode.Replicated.Replicas == nil {
		one := uint64(1)
		s.Mode.Replicated.Replicas = &one
	}
	// What is empty in a list or a map is not there on the other side, and what is empty but an object is.
	*s = s.clone()
	return nil
}

var (
	serviceNames = regexp.MustCompile(`^[a-zA-Z0-9](?:[-_]*[A-Za-z0-9]+)*$`)
	secretNames  = regexp.MustCompile(`^[a-zA-Z0-9]+(?:[a-zA-Z0-9-_.]*[a-zA-Z0-9])?$`)
	conditions   = regexp.MustCompile(`^\s*([a-zA-Z_][a-zA-Z0-9\-_.]+)\s*(==|!=)\s*([a-zA-Z0-9:\-_\s.*()?+\[\]\\^$|/]+?)\s*$`)
)

// validate is what the swarm refuses by itself.
func (s *serviceSpec) validate() error {
	t, c := &s.TaskTemplate, s.TaskTemplate.ContainerSpec
	switch {
	case s.Name == "":
		return refuse(400, "the fake: Docker would invent a name")
	case !serviceNames.MatchString(s.Name):
		return invalid("name must be valid as a DNS name component")
	case len(s.Name) > 63:
		return invalid("name must be 63 characters or fewer")
	}
	if r := t.Resources; r != nil {
		for _, a := range []*amounts{r.Limits, r.Reservations} {
			if a != nil && a.MemoryBytes != 0 && a.MemoryBytes < 4<<20 {
				return invalid("invalid memory value %d: Must be at least 4MiB", a.MemoryBytes)
			}
		}
	}
	if t.Placement != nil {
		for _, one := range t.Placement.Constraints {
			if !conditions.MatchString(one) {
				return refuse(500, "rpc error: code = Unknown desc = constraint expected one operator from ==, !=")
			}
		}
	}
	files := map[string]string{}
	for _, r := range c.Secrets {
		switch {
		case r.SecretID == "" || r.SecretName == "":
			return invalid("malformed secret reference")
		case r.File == nil:
			return invalid("malformed secret reference, no target provided")
		case r.File.Name == "":
			return invalid("malformed file secret reference, invalid target file name provided")
		case files[r.File.Name] != "":
			return invalid("secret references '%s' and '%s' have a conflicting target: '%s'", files[r.File.Name], r.SecretName, r.File.Name)
		}
		files[r.File.Name] = r.SecretName
	}
	if c.Image == "" {
		return invalid("ContainerSpec: image reference must be provided")
	}
	if _, err := engine.ParseReference(c.Image); err != nil || strings.ToLower(repositoryOf(c.Image)) != repositoryOf(c.Image) {
		return invalid("ContainerSpec: %q is not a valid repository/tag", c.Image)
	}
	targets := map[string]bool{}
	for _, m := range c.Mounts {
		if targets[m.Target] {
			return invalid("ContainerSpec: duplicate mount point: %s", m.Target)
		}
		targets[m.Target] = true
	}
	if h := c.Healthcheck; h != nil {
		for name, d := range map[string]time.Duration{"Interval": h.Interval, "Timeout": h.Timeout, "StartPeriod": h.StartPeriod, "StartInterval": h.StartInterval} {
			if d != 0 && d < time.Millisecond {
				return invalid("ContainerSpec: %s in HealthConfig cannot be less than 1ms", name)
			}
		}
		if h.Retries < 0 {
			return invalid("ContainerSpec: Retries in HealthConfig cannot be negative")
		}
	}
	if u := s.UpdateConfig; u != nil {
		if u.Monitor < 0 || u.Delay < 0 {
			return invalid("TaskSpec: update-monitor cannot be negative")
		}
		if u.MaxFailureRatio < 0 || u.MaxFailureRatio > 1 {
			return invalid("TaskSpec: update-maxfailureratio cannot be less than 0 or bigger than 1")
		}
	}
	published := map[string]bool{}
	for _, p := range s.ports() {
		if s.EndpointSpec.Mode == "dnsrr" && p.PublishMode == "ingress" {
			return invalid("EndpointSpec: port published with ingress mode can't be used with dnsrr mode")
		}
		if p.PublishedPort == 0 {
			continue
		}
		if published[p.key()] {
			return invalid("EndpointSpec: duplicate published ports provided")
		}
		published[p.key()] = true
	}
	return nil
}

func repositoryOf(image string) string {
	r, _ := engine.ParseReference(image)
	return r.Repository
}

func (s *serviceSpec) ports() []portConfig {
	if s.EndpointSpec == nil {
		return nil
	}
	return s.EndpointSpec.Ports
}

func (p portConfig) key() string { return written([]any{p.Protocol, p.PublishedPort}) }

// placed says whether a node fits the constraints.
func (t taskSpec) placed(n *SwarmNode) bool {
	if t.Placement == nil {
		return true
	}
	for _, one := range t.Placement.Constraints {
		m := conditions.FindStringSubmatch(one)
		if m == nil {
			return false
		}
		value := ""
		switch strings.ToLower(m[1]) {
		case "node.id":
			value = n.ID
		case "node.hostname":
			value = n.Hostname
		case "node.role":
			value = n.Role
		case "node.platform.os":
			value = "linux"
		default:
			return false // the fake's nodes have no labels
		}
		if strings.EqualFold(value, m[3]) != (m[2] == "==") {
			return false
		}
	}
	return true
}
