package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ServiceDocument is the specification of a service (the API's ServiceSpec) as Docker wrote it, or as ServiceSpec.Document does. Its methods change one thing and leave
// everything else byte for byte, also what this program does not know: an update has to send the whole of it, and what is missing the service has no longer.
//
// It has the environment, and so prints as ***.
type ServiceDocument json.RawMessage

// MarshalJSON gives it as it is.
func (d ServiceDocument) MarshalJSON() ([]byte, error) { return json.RawMessage(d).MarshalJSON() }

// UnmarshalJSON takes it as it is.
func (d *ServiceDocument) UnmarshalJSON(raw []byte) error {
	return (*json.RawMessage)(d).UnmarshalJSON(raw)
}

func (ServiceDocument) String() string { return "***" }

// GoString too.
func (ServiceDocument) GoString() string { return "***" }

// at gives the value at a path, nil when there is none.
func (d ServiceDocument) at(path ...string) json.RawMessage {
	raw := json.RawMessage(d)
	for _, name := range path {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return nil
		}
		raw = fields[name]
	}
	return raw
}

// with puts a value at a path. The objects above it are made when they are missing.
func (d ServiceDocument) with(value any, path ...string) (ServiceDocument, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	out, err := put(json.RawMessage(d), raw, path)
	return ServiceDocument(out), err
}

func put(raw, value json.RawMessage, path []string) (json.RawMessage, error) {
	if len(path) == 0 {
		return value, nil
	}
	fields := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, errors.New("the specification of the service cannot be understood")
		}
	}
	if fields == nil { // null
		fields = map[string]json.RawMessage{}
	}
	inner, err := put(fields[path[0]], value, path[1:])
	if err != nil {
		return nil, err
	}
	fields[path[0]] = inner
	return json.Marshal(fields)
}

// Name is the service's.
func (d ServiceDocument) Name() string {
	var name string
	_ = json.Unmarshal(d.at("Name"), &name)
	return name
}

// Labels are those of the service itself, not of its containers.
func (d ServiceDocument) Labels() map[string]string {
	var labels map[string]string
	_ = json.Unmarshal(d.at("Labels"), &labels)
	return labels
}

// Image is that of the containers, mostly with a tag and a digest: "app:1@sha256:...". It is "" for a service without containers.
func (d ServiceDocument) Image() string {
	var image string
	_ = json.Unmarshal(d.at("TaskTemplate", "ContainerSpec", "Image"), &image)
	return image
}

// WithLabels takes the place of all labels of the service. An update with nothing else in it replaces no task.
func (d ServiceDocument) WithLabels(labels map[string]string) (ServiceDocument, error) {
	if labels == nil {
		labels = map[string]string{}
	}
	return d.with(labels, "Labels")
}

// WithUpdatesOf takes the way of updating and of rolling back from another specification. It is no part of a task, so an update with nothing else in it replaces none.
func (d ServiceDocument) WithUpdatesOf(other ServiceDocument) (ServiceDocument, error) {
	for _, name := range []string{"UpdateConfig", "RollbackConfig"} {
		config := other.at(name)
		if len(config) == 0 {
			continue
		}
		var err error
		if d, err = d.with(config, name); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// Replicas is how many tasks are wanted; false when the service has none of its own, as a global one.
func (d ServiceDocument) Replicas() (uint64, bool) {
	raw := d.at("Mode", "Replicated")
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var mode struct{ Replicas *uint64 }
	if json.Unmarshal(raw, &mode) != nil {
		return 0, false
	}
	if mode.Replicas == nil {
		return 1, true
	}
	return *mode.Replicas, true
}

// WithReplicas scales, also to 0. An update with nothing else in it replaces no task that stays.
func (d ServiceDocument) WithReplicas(n uint64) (ServiceDocument, error) {
	if _, ok := d.Replicas(); !ok {
		return nil, errors.New("the service is not a replicated one, so it cannot be scaled")
	}
	return d.with(n, "Mode", "Replicated", "Replicas")
}

// ForceUpdate is a number in the template that has no meaning of its own.
func (d ServiceDocument) ForceUpdate() uint64 {
	var n uint64
	_ = json.Unmarshal(d.at("TaskTemplate", "ForceUpdate"), &n)
	return n
}

// WithForceUpdate changes it: with another number an update replaces all tasks though nothing else is new.
func (d ServiceDocument) WithForceUpdate(n uint64) (ServiceDocument, error) {
	return d.with(n, "TaskTemplate", "ForceUpdate")
}

// TaskTemplate is what the tasks are made of, for SameTemplate.
func (d ServiceDocument) TaskTemplate() json.RawMessage { return d.at("TaskTemplate") }

// EndpointSpec has the published ports.
func (d ServiceDocument) EndpointSpec() json.RawMessage { return d.at("EndpointSpec") }

// DNS are the servers of the containers, in their order.
func (d ServiceDocument) DNS() []string {
	var servers []string
	_ = json.Unmarshal(d.at("TaskTemplate", "ContainerSpec", "DNSConfig", "Nameservers"), &servers)
	return servers
}

// Constraints say on which nodes the tasks may run.
func (d ServiceDocument) Constraints() []string {
	var constraints []string
	_ = json.Unmarshal(d.at("TaskTemplate", "Placement", "Constraints"), &constraints)
	return constraints
}

// HasMounts says whether the containers have volumes or paths of the machine.
func (d ServiceDocument) HasMounts() bool {
	var mounts []json.RawMessage
	_ = json.Unmarshal(d.at("TaskTemplate", "ContainerSpec", "Mounts"), &mounts)
	return len(mounts) > 0
}

// SecretIDs are those of the secrets that the containers have as files.
func (d ServiceDocument) SecretIDs() (ids []string) {
	var secrets []struct{ SecretID string }
	_ = json.Unmarshal(d.at("TaskTemplate", "ContainerSpec", "Secrets"), &secrets)
	for _, s := range secrets {
		ids = append(ids, s.SecretID)
	}
	return ids
}

// SecretNames are the names of the secrets that the containers mount as files.
func (d ServiceDocument) SecretNames() (names []string) {
	var secrets []struct{ SecretName string }
	_ = json.Unmarshal(d.at("TaskTemplate", "ContainerSpec", "Secrets"), &secrets)
	for _, s := range secrets {
		if s.SecretName != "" {
			names = append(names, s.SecretName)
		}
	}
	return names
}

// ConfigIDs are the IDs of the Swarm configs that the containers mount.
func (d ServiceDocument) ConfigIDs() (ids []string) {
	var configs []struct{ ConfigID string }
	_ = json.Unmarshal(d.at("TaskTemplate", "ContainerSpec", "Configs"), &configs)
	for _, cfg := range configs {
		if cfg.ConfigID != "" {
			ids = append(ids, cfg.ConfigID)
		}
	}
	return ids
}

// ConfigNames are the names of the Swarm configs that the containers mount.
func (d ServiceDocument) ConfigNames() (names []string) {
	var configs []struct{ ConfigName string }
	_ = json.Unmarshal(d.at("TaskTemplate", "ContainerSpec", "Configs"), &configs)
	for _, cfg := range configs {
		if cfg.ConfigName != "" {
			names = append(names, cfg.ConfigName)
		}
	}
	return names
}

// VolumeNames are the named Docker volumes that the containers mount.
func (d ServiceDocument) VolumeNames() (names []string) {
	var mounts []struct{ Type, Source string }
	_ = json.Unmarshal(d.at("TaskTemplate", "ContainerSpec", "Mounts"), &mounts)
	for _, m := range mounts {
		if (m.Type == "" || m.Type == "volume") && m.Source != "" {
			names = append(names, m.Source)
		}
	}
	return names
}

// Mounts are the volume and bind mounts that the containers declare.
func (d ServiceDocument) Mounts() (mounts []ServiceMount) {
	var raw []struct {
		Type     string
		Source   string
		Target   string
		ReadOnly bool
	}
	_ = json.Unmarshal(d.at("TaskTemplate", "ContainerSpec", "Mounts"), &raw)
	for _, m := range raw {
		kind := cmp.Or(m.Type, "volume")
		if kind != "volume" && kind != "bind" {
			continue
		}
		mounts = append(mounts, ServiceMount{Type: kind, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	return mounts
}

// NetworkIDs are those of the networks of the tasks.
func (d ServiceDocument) NetworkIDs() (ids []string) {
	for _, at := range [][]string{{"TaskTemplate", "Networks"}, {"Networks"}} { // the second is where Docker's old clients wrote them
		var networks []struct{ Target string }
		_ = json.Unmarshal(d.at(at...), &networks)
		for _, n := range networks {
			if n.Target != "" && !slices.Contains(ids, n.Target) {
				ids = append(ids, n.Target)
			}
		}
	}
	return ids
}

// Ports are those that it asks for. Published is 0 when Swarm or Docker is to choose.
func (d ServiceDocument) Ports() (ports []Port) {
	var body []portBody
	_ = json.Unmarshal(d.at("EndpointSpec", "Ports"), &body)
	for _, p := range body {
		ports = append(ports, Port{Target: p.TargetPort, Published: p.PublishedPort, Protocol: cmp.Or(p.Protocol, "tcp"), Mode: cmp.Or(p.PublishMode, "ingress")})
	}
	return ports
}

// Environment is that of the containers, with whatever is secret in it.
func (d ServiceDocument) Environment() []string { return d.environment() }

// environment is that of the containers.
func (d ServiceDocument) environment() []string {
	var env []string
	_ = json.Unmarshal(d.at("TaskTemplate", "ContainerSpec", "Env"), &env)
	return env
}

// ServiceSpec is what a new service is made of, or a complete new version of one. It is replicated, and its tasks are always started again. Fields that are empty
// are the image's or Docker's defaults.
type ServiceSpec struct {
	// Name is required, and never changes: Docker refuses another one with 501.
	Name string
	// Labels are the service's, ContainerLabels those of its containers. Only the second are a part of the tasks.
	Labels, ContainerLabels map[string]string
	Image                   string
	// Command takes the place of the image's entrypoint, and Args of its command.
	Command, Args []string
	// Env is NAME=value. Values of 4 bytes and more are kept out of errors.
	Env []string
	// Dir is where the program starts, absolute.
	Dir    string
	User   string
	Groups []string
	Mounts []ServiceMount
	// StopGrace is the time between the request to stop and the kill; nil is 10 s.
	StopGrace *time.Duration
	Health    *HealthCheck
	// DNS are addresses of servers, in this order.
	DNS     []string
	Secrets []ServiceSecret
	// Init puts a small init before the program; nil is the daemon's default.
	Init          *bool
	Sysctls       map[string]string
	CapabilityAdd []string
	// Memory is the limit in bytes, 0 for none. Docker wants at least 4 MiB.
	Memory int64
	// Constraints are like "node.id==9gfwa51y4mfoxbm5bqqd1ys4h".
	Constraints []string
	Networks    []ServiceNetwork
	// ForceUpdate has to be that of the service as it is: another one replaces the tasks.
	ForceUpdate uint64

	Replicas uint64
	// Update and Rollback say how tasks are replaced. Without a Rollback Docker puts the old version back with stop-first, whatever Update says.
	Update, Rollback *UpdateConfig
	Ports            []Port
}

// String leaves out everything that could be a secret.
func (s ServiceSpec) String() string { return fmt.Sprintf("service %s of %s", s.Name, s.Image) }

// GoString too.
func (s ServiceSpec) GoString() string { return s.String() }

// ServiceMount is a volume, or a path of the machine, in the containers.
type ServiceMount struct {
	// Type is volume or bind.
	Type string
	// Source is the volume's name or the path. Docker makes a volume that is missing, on the node of the task; a path that is missing lets the task fail.
	Source, Target string
	ReadOnly       bool
}

// HealthCheck decides when a task is running, and when it has failed. Numbers that are 0 are the image's or Docker's: 30 s, 30 s, 0 s, 5 s, 3.
type HealthCheck struct {
	// Test is CMD-SHELL and a command, CMD and its arguments, or NONE.
	Test                                          []string
	Interval, Timeout, StartPeriod, StartInterval time.Duration
	Retries                                       int
}

// ServiceSecret is a secret as a file below /run/secrets.
type ServiceSecret struct {
	// ID and Name are both needed, and have to belong together: IsMissingReference otherwise.
	ID, Name string
	// File is the file's name.
	File     string
	UID, GID string
	Mode     uint32
}

// ServiceNetwork is a network of the tasks.
type ServiceNetwork struct {
	// Target is the network's ID. Docker takes a name too, and writes the ID in its place.
	Target  string
	Aliases []string
}

// How tasks are replaced.
const (
	StartFirst = "start-first"
	StopFirst  = "stop-first"

	OnFailurePause    = "pause"
	OnFailureContinue = "continue"
	OnFailureRollback = "rollback"
)

// UpdateConfig is how tasks are replaced.
type UpdateConfig struct {
	// Parallelism is how many at once; 0 is all.
	Parallelism uint64
	// Order is StartFirst or StopFirst, which is Docker's default.
	Order string
	// Monitor is how long after its start the failure of a task is one of the update; 0 is 5 s. The update is completed no sooner.
	Monitor time.Duration
	// FailureAction is one of OnFailure; "" is OnFailurePause.
	FailureAction string
}

// Port is one that a service publishes.
type Port struct {
	Target, Published uint32
	// Protocol is tcp, udp or sctp; "" is tcp.
	Protocol string
	// Mode is ingress, on every node of the swarm, or host, only where a task runs; "" is ingress.
	Mode string
}

type nanoseconds = time.Duration // Docker counts them in its JSON too

type serviceBody struct {
	Name         string
	Labels       map[string]string
	TaskTemplate struct {
		ContainerSpec struct {
			Image           string
			Labels          map[string]string `json:",omitempty"`
			Command         []string          `json:",omitempty"`
			Args            []string          `json:",omitempty"`
			Env             []string          `json:",omitempty"`
			Dir             string            `json:",omitempty"`
			User            string            `json:",omitempty"`
			Groups          []string          `json:",omitempty"`
			Init            *bool             `json:",omitempty"`
			Mounts          []mountBody       `json:",omitempty"`
			StopGracePeriod *nanoseconds      `json:",omitempty"`
			Healthcheck     *healthBody       `json:",omitempty"`
			DNSConfig       *dnsBody          `json:",omitempty"`
			Secrets         []secretBody      `json:",omitempty"`
			Sysctls         map[string]string `json:",omitempty"`
			CapabilityAdd   []string          `json:",omitempty"`
		}
		Resources     *resourcesBody `json:",omitempty"`
		RestartPolicy struct{ Condition string }
		Placement     *placementBody    `json:",omitempty"`
		Networks      []attachmentsBody `json:",omitempty"`
		ForceUpdate   uint64
		Runtime       string
	}
	Mode struct {
		Replicated struct{ Replicas uint64 }
	}
	UpdateConfig   *updateBody `json:",omitempty"`
	RollbackConfig *updateBody `json:",omitempty"`
	EndpointSpec   struct {
		Mode  string
		Ports []portBody `json:",omitempty"`
	}
}

type healthBody struct {
	Test        []string    `json:",omitempty"`
	Interval    nanoseconds `json:",omitempty"`
	Timeout     nanoseconds `json:",omitempty"`
	StartPeriod nanoseconds `json:",omitempty"`
	// StartInterval is the pause between the checks in the StartPeriod.
	StartInterval nanoseconds `json:",omitempty"`
	Retries       int         `json:",omitempty"`
}

type dnsBody struct{ Nameservers []string }

type secretBody struct {
	File struct {
		Name, UID, GID string
		Mode           uint32
	}
	SecretID, SecretName string
}

type resourcesBody struct{ Limits struct{ MemoryBytes int64 } }

type placementBody struct{ Constraints []string }

type attachmentsBody struct {
	Target  string
	Aliases []string `json:",omitempty"`
}

type updateBody struct {
	Parallelism   uint64
	FailureAction string      `json:",omitempty"`
	Monitor       nanoseconds `json:",omitempty"`
	Order         string      `json:",omitempty"`
}

func (u *UpdateConfig) body() *updateBody {
	if u == nil {
		return nil
	}
	return &updateBody{Parallelism: u.Parallelism, FailureAction: u.FailureAction, Monitor: u.Monitor, Order: u.Order}
}

type portBody struct {
	Protocol      string `json:",omitempty"`
	TargetPort    uint32 `json:",omitempty"`
	PublishedPort uint32 `json:",omitempty"`
	PublishMode   string `json:",omitempty"`
}

// Document writes the specification for CreateService and UpdateService.
func (s ServiceSpec) Document() (ServiceDocument, error) {
	if s.Name == "" || s.Image == "" {
		return nil, errors.New("a service needs a name and an image")
	}
	if err := checkEnvironment(s.Env); err != nil {
		return nil, err
	}
	var b serviceBody
	b.Name, b.Labels = s.Name, s.Labels
	if b.Labels == nil {
		b.Labels = map[string]string{}
	}
	c := &b.TaskTemplate.ContainerSpec
	c.Image, c.Labels, c.Command, c.Args, c.Env, c.Dir, c.User, c.Groups = s.Image, s.ContainerLabels, s.Command, s.Args, s.Env, s.Dir, s.User, s.Groups
	c.Init, c.StopGracePeriod, c.Sysctls, c.CapabilityAdd = s.Init, s.StopGrace, s.Sysctls, s.CapabilityAdd
	for _, m := range s.Mounts {
		if m.Type != "volume" && m.Type != "bind" || m.Source == "" {
			// Docker takes no type for a bind mount, and would make a nameless volume without a source.
			return nil, fmt.Errorf("the mount at %s is of the type %q and from %q", clip(m.Target, 200), clip(m.Type, 20), clip(m.Source, 200))
		}
		c.Mounts = append(c.Mounts, mountBody{Type: m.Type, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	if h := s.Health; h != nil {
		c.Healthcheck = &healthBody{Test: h.Test, Interval: h.Interval, Timeout: h.Timeout, StartPeriod: h.StartPeriod, StartInterval: h.StartInterval, Retries: h.Retries}
	}
	if len(s.DNS) > 0 {
		c.DNSConfig = &dnsBody{Nameservers: s.DNS}
	}
	for _, one := range s.Secrets {
		ref := secretBody{SecretID: one.ID, SecretName: one.Name}
		ref.File.Name, ref.File.UID, ref.File.GID, ref.File.Mode = one.File, one.UID, one.GID, one.Mode
		c.Secrets = append(c.Secrets, ref)
	}
	t := &b.TaskTemplate
	t.RestartPolicy.Condition, t.ForceUpdate, t.Runtime = "any", s.ForceUpdate, "container"
	if s.Memory != 0 {
		t.Resources = &resourcesBody{}
		t.Resources.Limits.MemoryBytes = s.Memory
	}
	if len(s.Constraints) > 0 {
		t.Placement = &placementBody{Constraints: s.Constraints}
	}
	for _, n := range s.Networks {
		t.Networks = append(t.Networks, attachmentsBody(n))
	}
	b.Mode.Replicated.Replicas = s.Replicas
	b.UpdateConfig, b.RollbackConfig = s.Update.body(), s.Rollback.body()
	b.EndpointSpec.Mode = "vip"
	for _, p := range s.Ports {
		b.EndpointSpec.Ports = append(b.EndpointSpec.Ports, portBody{Protocol: p.Protocol, TargetPort: p.Target, PublishedPort: p.Published, PublishMode: p.Mode})
	}
	raw, err := json.Marshal(b)
	return ServiceDocument(raw), err
}

func checkEnvironment(env []string) error {
	for i, e := range env {
		// Docker would quote the whole variable in its refusal.
		if name, _, _ := strings.Cut(e, "="); name == "" || strings.ContainsRune(e, 0) {
			return fmt.Errorf("variable %d of the environment has no name, or a zero byte", i+1)
		}
	}
	return nil
}

// The states of an update.
const (
	UpdateUpdating          = "updating"
	UpdatePaused            = "paused"
	UpdateCompleted         = "completed"
	UpdateRollbackStarted   = "rollback_started"
	UpdateRollbackPaused    = "rollback_paused"
	UpdateRollbackCompleted = "rollback_completed"
)

// UpdateStatus is how far Swarm is with replacing tasks.
type UpdateStatus struct {
	// State is one of the Update constants.
	State string
	// StartedAt is by the clock of a manager, and stays that of the update while it is rolled back. CompletedAt is zero before the end.
	StartedAt, CompletedAt time.Time
	// Message is for people. It names the task that failed, until the rollback is completed.
	Message string
}

// VirtualIP is the address of a service in a network, with the length of the network's prefix.
type VirtualIP struct {
	NetworkID string
	Addr      netip.Prefix
}

// Service is one as Swarm has it.
type Service struct {
	ID string
	// Version is what an update has to name. Each change raises it, also those that Swarm makes itself, such as each step of an update.
	Version              uint64
	CreatedAt, UpdatedAt time.Time

	Name   string
	Labels map[string]string
	Image  string
	// Replicas is how many tasks are wanted. Replicated is false for a global service or a job, which has no such number.
	Replicas   uint64
	Replicated bool

	// Update is that of the last change that replaced tasks; nil when there was none since the last change of any kind. Swarm clears it with each accepted update and sets it when it
	// begins to replace tasks, a moment later. An update of only the labels or replicas never gets one, nor does a new service.
	Update *UpdateStatus
	// Spec is the specification now. After a rollback began it is the whole one of before, with the labels of the service too.
	Spec ServiceDocument
	// PreviousSpec is that before the last update; nil when there is none, as after a rollback. PreviousLabels are its labels.
	PreviousSpec   ServiceDocument
	PreviousLabels map[string]string

	// VirtualIPs come a moment after the service.
	VirtualIPs []VirtualIP
	Ports      []Port

	// Raw is the whole document, with the environment.
	Raw json.RawMessage
}

// String leaves out Raw and the specifications.
func (s Service) String() string { return "service " + s.Name + " " + s.ID }

// GoString too.
func (s Service) GoString() string { return s.String() }

func parseService(raw json.RawMessage) (Service, error) {
	var doc struct {
		ID                   string
		Version              struct{ Index uint64 }
		CreatedAt, UpdatedAt moment
		Spec                 ServiceDocument
		PreviousSpec         *ServiceDocument
		UpdateStatus         *struct {
			State, Message         string
			StartedAt, CompletedAt moment
		}
		Endpoint struct {
			Ports      []portBody
			VirtualIPs []struct{ NetworkID, Addr string }
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Service{}, err
	}
	s := Service{ID: doc.ID, Version: doc.Version.Index, CreatedAt: doc.CreatedAt.Time, UpdatedAt: doc.UpdatedAt.Time,
		Name: doc.Spec.Name(), Labels: doc.Spec.Labels(), Spec: doc.Spec, Raw: raw}
	s.Replicas, s.Replicated = doc.Spec.Replicas()
	s.Image = doc.Spec.Image()
	if doc.PreviousSpec != nil {
		s.PreviousSpec, s.PreviousLabels = *doc.PreviousSpec, doc.PreviousSpec.Labels()
	}
	if u := doc.UpdateStatus; u != nil && u.State != "" {
		s.Update = &UpdateStatus{State: u.State, Message: u.Message, StartedAt: u.StartedAt.Time, CompletedAt: u.CompletedAt.Time}
	}
	for _, v := range doc.Endpoint.VirtualIPs {
		// A network that is being set up has none yet.
		if at, err := netip.ParsePrefix(v.Addr); err == nil {
			s.VirtualIPs = append(s.VirtualIPs, VirtualIP{NetworkID: v.NetworkID, Addr: at})
		}
	}
	for _, p := range doc.Endpoint.Ports {
		s.Ports = append(s.Ports, Port{Target: p.TargetPort, Published: p.PublishedPort, Protocol: p.Protocol, Mode: p.PublishMode})
	}
	return s, nil
}

var swarmIDs = regexp.MustCompile(`^[0-9a-z]{25}$`)

// checkSwarmID refuses what is not a whole ID of Swarm's. Docker takes a name and the beginning of an ID too, and would act on another one.
func checkSwarmID(op, id string) error {
	if !swarmIDs.MatchString(id) {
		return &Error{Op: op, Message: fmt.Sprintf("%q is not an ID of Swarm's", clip(id, 100))}
	}
	return nil
}

func labelQuery(labels []string) url.Values {
	query := url.Values{}
	if len(labels) > 0 {
		query.Set("filters", filters(map[string][]string{"label": labels}))
	}
	return query
}

// Services lists them, whole. Each label is "name" or "name=value"; a service has to have all of them. IsNoSwarm: nothing is known of them.
func (c *Client) Services(ctx context.Context, labels ...string) ([]Service, error) {
	const op = "list services"
	var list []json.RawMessage
	if _, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/services", query: labelQuery(labels)}, maxSwarmList, &list); err != nil {
		return nil, err
	}
	out := make([]Service, 0, len(list))
	for _, raw := range list {
		s, err := parseService(raw)
		if err != nil {
			return nil, c.unread(ctx, op, err)
		}
		out = append(out, s)
	}
	return out, nil
}

// Service reads one by its ID or name.
func (c *Client) Service(ctx context.Context, name string) (Service, error) {
	const op = "inspect service"
	if err := checkWhole(op, name); err != nil {
		return Service{}, err
	}
	var raw json.RawMessage
	if _, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/services/" + name}, maxInspect, &raw); err != nil {
		return Service{}, err
	}
	s, err := parseService(raw)
	if err != nil {
		return Service{}, c.unread(ctx, op, err)
	}
	if s.ID != name && s.Name != name {
		// Docker also takes the beginning of an ID.
		return Service{}, &Error{Op: op, Status: http.StatusNotFound, Message: "service " + name + " not found"}
	}
	return s, nil
}

// serviceRequest is one with a specification, and with the login that Swarm gives to the nodes.
func serviceRequest(op, path string, query url.Values, spec ServiceDocument, login *Login) request {
	r := request{op: op, method: http.MethodPost, path: path, query: query, body: spec}
	for _, e := range spec.environment() {
		if _, v, _ := strings.Cut(e, "="); len(v) >= 4 {
			r.secrets.values = append(r.secrets.values, v)
		}
	}
	if login != nil {
		h := login.hidden()
		r.login, r.secrets.values, r.secrets.words = login.header(), append(r.secrets.values, h.values...), h.words
	}
	return r
}

// CreateService makes a service, and does not wait for its tasks. The login (which may be nil) stays with the service: Swarm gives it to each node that pulls the image.
//
// 409: the name is taken. IsMissingReference: a network or a secret is not there. 400 also for a port that another service publishes. That the image is missing is found
// out only by the tasks. After a timeout or a broken connection the service may be there all the same: look for it by its name.
func (c *Client) CreateService(ctx context.Context, spec ServiceDocument, login *Login) (id string, warnings []string, err error) {
	const op = "create service"
	if spec.Name() == "" {
		// Docker would invent one.
		return "", nil, &Error{Op: op, Message: "the specification has no name"}
	}
	var out struct {
		ID       string
		Warnings []string
	}
	_, err = c.call(ctx, c.within(callTimeout), serviceRequest(op, "/services/create", nil, spec, login), maxInspect, &out)
	if err == nil && out.ID == "" {
		err = &Error{Op: op, Message: "the answer has no ID"}
	}
	return out.ID, out.Warnings, err
}

// UpdateService replaces the whole specification of a service, and does not wait for its tasks. version is that of the service that was read before; IsOutOfSequence: it
// is another one by now. Without a login the service keeps the one that it has.
//
// Swarm replaces the tasks when TaskTemplate or EndpointSpec are written differently than before (see SameTemplate), and goes on with a new update at once when one is running. A 501
// is for another name or mode.
func (c *Client) UpdateService(ctx context.Context, id string, version uint64, spec ServiceDocument, login *Login) (warnings []string, err error) {
	const op = "update service"
	if err := checkSwarmID(op, id); err != nil {
		return nil, err
	}
	if spec.Name() == "" {
		return nil, &Error{Op: op, Message: "the specification has no name"}
	}
	// No registryAuthFrom: the default is "spec", the service as it is.
	query := url.Values{"version": {strconv.FormatUint(version, 10)}}
	var out struct{ Warnings []string }
	_, err = c.call(ctx, c.within(callTimeout), serviceRequest(op, "/services/"+id+"/update", query, spec, login), maxInspect, &out)
	return out.Warnings, err
}

// RemoveService removes a service. Swarm stops its tasks after that: their containers may be there for a while, with their ports, names and volumes.
func (c *Client) RemoveService(ctx context.Context, id string) error {
	const op = "remove service"
	if err := checkSwarmID(op, id); err != nil {
		return err
	}
	_, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodDelete, path: "/services/" + id}, 0, nil)
	return err
}

// The labels that Swarm gives the containers of its tasks.
const (
	LabelTaskID      = "com.docker.swarm.task.id"
	LabelServiceID   = "com.docker.swarm.service.id"
	LabelServiceName = "com.docker.swarm.service.name"
	LabelNodeID      = "com.docker.swarm.node.id"
)

// The states of a task that matter most. The others on the way to running are new, pending, assigned, accepted, preparing, ready; those of an end are complete, orphaned and remove.
const (
	TaskStarting = "starting"
	// TaskRunning: its container runs, and is healthy when it has a health check.
	TaskRunning  = "running"
	TaskShutdown = "shutdown"
	TaskFailed   = "failed"
	// TaskRejected: its container was never made, as when the image is missing.
	TaskRejected = "rejected"
	// TaskComplete: it ended by itself with exit code 0.
	TaskComplete = "complete"
)

// Task is one container of a service, from its planning to after its end. Swarm never starts one again, but makes another one in the same slot, and keeps the last 5 of a slot.
type Task struct {
	ID, ServiceID string
	// Slot is the number of the replica, from 1.
	Slot int
	// NodeID is "" until it has its place.
	NodeID    string
	CreatedAt time.Time
	// DesiredState is running (or ready, for a moment) for one that Swarm wants, and shutdown or remove for one that it does not.
	DesiredState string
	// State is what it is, since At. Message is for people, and Err why it failed or has no place.
	State, Message, Err string
	At                  time.Time
	// ContainerID is "" until there is one.
	ContainerID string
	// ExitCode is nil until the container has ended.
	ExitCode *int
	Image    string
	// Labels are those of its container (ContainerSpec.Labels).
	Labels map[string]string
	// Spec is the TaskTemplate that it was made of, with the environment.
	Spec json.RawMessage
}

// String leaves out Spec.
func (t Task) String() string { return "task " + t.ID }

// GoString too.
func (t Task) GoString() string { return t.String() }

// Ended says that it does not run and never will again.
func (t Task) Ended() bool {
	return slices.Contains([]string{TaskComplete, TaskShutdown, TaskFailed, TaskRejected, "orphaned", "remove"}, t.State)
}

type taskBody struct {
	ID, ServiceID, NodeID, DesiredState string
	Slot                                int
	CreatedAt                           moment
	Spec                                json.RawMessage
	Status                              struct {
		Timestamp           moment
		State, Message, Err string
		ContainerStatus     *struct {
			ContainerID string
			ExitCode    int
		}
	}
}

func (b taskBody) task() Task {
	t := Task{ID: b.ID, ServiceID: b.ServiceID, NodeID: b.NodeID, Slot: b.Slot, CreatedAt: b.CreatedAt.Time, DesiredState: b.DesiredState,
		State: b.Status.State, Message: b.Status.Message, Err: b.Status.Err, At: b.Status.Timestamp.Time, Spec: b.Spec}
	var spec struct {
		ContainerSpec struct {
			Image  string
			Labels map[string]string
		}
	}
	_ = json.Unmarshal(b.Spec, &spec)
	t.Image, t.Labels = spec.ContainerSpec.Image, spec.ContainerSpec.Labels
	if c := b.Status.ContainerStatus; c != nil {
		if t.ContainerID = c.ContainerID; t.ContainerID != "" && t.Ended() {
			t.ExitCode = &c.ExitCode
		}
	}
	return t
}

// Tasks lists those of services, by their IDs, in no particular order; without any those of all. 404: one of the services is not there.
func (c *Client) Tasks(ctx context.Context, services ...string) ([]Task, error) {
	const op = "list tasks"
	query := url.Values{}
	for _, id := range services {
		if err := checkSwarmID(op, id); err != nil {
			return nil, err
		}
	}
	if len(services) > 0 {
		query.Set("filters", filters(map[string][]string{"service": services}))
	}
	var list []taskBody
	if _, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/tasks", query: query}, maxSwarmList, &list); err != nil {
		return nil, err
	}
	out := make([]Task, 0, len(list))
	for _, b := range list {
		out = append(out, b.task())
	}
	return out, nil
}

// maxTaskLines are always whole within the default bound of bytes.
const maxTaskLines = 200

// TaskLogs reads the end of a task's log, from whichever node has it: the last lines, at most 200, that have no more than maxBytes together. What came before an error is
// given beside it: Docker waits for a node that is away, until the timeout.
func (c *Client) TaskLogs(ctx context.Context, id string, lines, maxBytes int) (Logs, error) {
	const op = "read the log of task"
	if err := checkSwarmID(op, id); err != nil {
		return Logs{}, err
	}
	lines = min(max(lines, 1), maxTaskLines)
	query := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}, "tail": {strconv.Itoa(lines)}}
	out, err := c.logs(ctx, op, "/tasks/"+id+"/logs", query, LogOptions{Timestamps: true, Limit: lines})
	size := 0
	for i, l := range slices.Backward(out.Lines) {
		if size += len(l.Text) + 1; size > maxBytes {
			out.Lines = out.Lines[i+1:]
			break
		}
	}
	return out, err
}

// SwarmNode is a node of the swarm.
type SwarmNode struct {
	ID, Hostname string
	// Role is manager or worker, State ready, down, disconnected or unknown, and Availability active, pause or drain.
	Role, State, Availability string
	// UpdatedAt is when anything of it changed, as when it was away and is there again. Zero when Docker does not say.
	UpdatedAt time.Time
}

// SwarmNodes lists them.
func (c *Client) SwarmNodes(ctx context.Context) ([]SwarmNode, error) {
	var list []struct {
		ID          string
		Spec        struct{ Role, Availability string }
		Description struct{ Hostname string }
		Status      struct{ State string }
		UpdatedAt   moment
	}
	if _, err := c.call(ctx, c.within(callTimeout), request{op: "list nodes of the swarm", method: http.MethodGet, path: "/nodes"}, maxList, &list); err != nil {
		return nil, err
	}
	out := make([]SwarmNode, 0, len(list))
	for _, n := range list {
		out = append(out, SwarmNode{ID: n.ID, Hostname: n.Description.Hostname, Role: n.Spec.Role, State: n.Status.State, Availability: n.Spec.Availability, UpdatedAt: n.UpdatedAt.Time})
	}
	return out, nil
}

// Secret is one of the swarm's. Docker never shows what is in it.
type Secret struct {
	ID, Name  string
	Labels    map[string]string
	CreatedAt time.Time
}

func (c *Client) secrets(ctx context.Context, op string, query url.Values) ([]Secret, error) {
	var list []struct {
		ID        string
		CreatedAt moment
		Spec      struct {
			Name   string
			Labels map[string]string
		}
	}
	if _, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/secrets", query: query}, maxList, &list); err != nil {
		return nil, err
	}
	out := make([]Secret, 0, len(list))
	for _, s := range list {
		out = append(out, Secret{ID: s.ID, Name: s.Spec.Name, Labels: s.Spec.Labels, CreatedAt: s.CreatedAt.Time})
	}
	return out, nil
}

// Secrets lists them. Each label is "name" or "name=value"; a secret has to have all of them.
func (c *Client) Secrets(ctx context.Context, labels ...string) ([]Secret, error) {
	return c.secrets(ctx, "list secrets", labelQuery(labels))
}

// Secret finds one by its name; false when there is none.
func (c *Client) Secret(ctx context.Context, name string) (Secret, bool, error) {
	const op = "find secret"
	if err := checkWhole(op, name); err != nil {
		return Secret{}, false, err
	}
	// The filter takes the beginning of a name.
	list, err := c.secrets(ctx, op, url.Values{"filters": {filters(map[string][]string{"name": {name}})}})
	if err != nil {
		return Secret{}, false, err
	}
	i := slices.IndexFunc(list, func(s Secret) bool { return s.Name == name })
	if i < 0 {
		return Secret{}, false, nil
	}
	return list[i], true, nil
}

// CreateSecret makes one of 1 byte to 500 KB, which never changes. 409: there is one of that name.
func (c *Client) CreateSecret(ctx context.Context, name string, labels map[string]string, data []byte) (id string, err error) {
	const op = "create secret"
	if err := checkWhole(op, name); err != nil {
		return "", err
	}
	if labels = maps.Clone(labels); labels == nil {
		labels = map[string]string{}
	}
	body := struct {
		Name   string
		Labels map[string]string
		Data   []byte
	}{name, labels, data}
	written, _ := json.Marshal(data)
	secrets := hidden{values: []string{string(data), strings.Trim(string(written), `"`)}}
	var out struct{ ID string }
	_, err = c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodPost, path: "/secrets/create", body: body, secrets: secrets}, maxInspect, &out)
	if err == nil && out.ID == "" {
		err = &Error{Op: op, Message: "the answer has no ID"}
	}
	return out.ID, err
}

// RemoveSecret removes one. IsInUse: a service has it in its specification.
func (c *Client) RemoveSecret(ctx context.Context, id string) error {
	const op = "remove secret"
	if err := checkSwarmID(op, id); err != nil {
		return err
	}
	_, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodDelete, path: "/secrets/" + id}, 0, nil)
	return err
}

// Config is one of the swarm's. Only its metadata is read here, never its data.
type Config struct {
	ID, Name             string
	Labels               map[string]string
	CreatedAt, UpdatedAt time.Time
}

// Configs lists the swarm's configs without reading their data. Each label is "name" or "name=value".
func (c *Client) Configs(ctx context.Context, labels ...string) ([]Config, error) {
	var list []struct {
		ID                   string
		CreatedAt, UpdatedAt moment
		Spec                 struct {
			Name   string
			Labels map[string]string
		}
	}
	if _, err := c.call(ctx, c.within(callTimeout), request{op: "list configs", method: http.MethodGet, path: "/configs", query: labelQuery(labels)}, maxList, &list); err != nil {
		return nil, err
	}
	out := make([]Config, 0, len(list))
	for _, cfg := range list {
		out = append(out, Config{ID: cfg.ID, Name: cfg.Spec.Name, Labels: cfg.Spec.Labels, CreatedAt: cfg.CreatedAt.Time, UpdatedAt: cfg.UpdatedAt.Time})
	}
	return out, nil
}

// TemplateDocument is a specification with nothing but a template, such as that of a task.
func TemplateDocument(template json.RawMessage) (ServiceDocument, error) {
	return ServiceDocument(nil).with(template, "TaskTemplate")
}
