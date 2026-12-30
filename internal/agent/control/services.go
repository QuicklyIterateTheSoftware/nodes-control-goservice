package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	servicesPath = "/nodes/api/agent/services"

	// MaxServiceInspect is the largest inspect document of a service that the control service takes, in bytes of JSON.
	MaxServiceInspect = 512 << 10

	maxServices = 10000
	maxSeconds  = 3600
	maxReplicas = 1000
)

// WantedReleased is a service that is to be left alone from now on: its labels are taken off, and it runs on.
const WantedReleased = "released"

// What the present generation of a service is.
const (
	OperationDeploy   = "deploy"
	OperationRestart  = "restart"
	OperationScale    = "scale"
	OperationTakeover = "takeover"
)

// RemoveService is the kind of a removal of a swarm service.
const RemoveService = "service"

// OwnLabels is what the labels of this network begin with. No definition has one.
const OwnLabels = "qits.nodes."

// WantedService is a service of the swarm that this node is the acting manager of. Of one that is wanted ended or released only the id, the generation and the name
// are checked.
type WantedService struct {
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
	Operation  string `json:"operation"`
	Wanted     string `json:"wanted"` // running, ended or released
	Consumer   string `json:"consumer"`
	// Name is "" until a takeover is done.
	Name string `json:"name"`
	// Application is the label of the service that is to be taken over, else "".
	Application string `json:"application"`
	// Replicas is nil until a takeover is done.
	Replicas *int `json:"replicas"`
	// Settled: the control service has the result of this generation. Begun: some manager reported that it had begun. Recreate: a definition that was healthy, so the service is made
	// again when it is gone.
	Settled  bool `json:"settled"`
	Begun    bool `json:"begun"`
	Recreate bool `json:"recreate"`
	// DataNodes are the ids in the swarm of the nodes that have all the volumes of the definition.
	DataNodes []string `json:"dataNodes"`
	// Definition is nil after a takeover, until the first one.
	Definition *ServiceDefinition `json:"definition"`
	// SecretNames are the variables in Sealed, which is sealed with the public key SealedFor. Both are nil when there is nothing secret, but also when it was not sealed for this node:
	// then SecretNames, or the SecretFiles of the definition, say what is missing.
	SecretNames []string `json:"secretNames"`
	Sealed      *string  `json:"sealed"`
	SealedFor   *string  `json:"sealedFor"`
	// KeepSecrets are Docker secrets that this definition does not name and that are not removed all the same: those of the version before.
	KeepSecrets []string `json:"keepSecrets"`
}

// ServiceDefinition is the request, without its secrets. What the document leaves out, or has as null, is filled in: the numbers and words with the defaults of the
// control service, and "", 0 or nil where that says that there is none.
type ServiceDefinition struct {
	Consumer   string `json:"consumer"`
	Swarm      string `json:"swarm"`
	Name       string `json:"name"`
	Deployment string `json:"deployment"`
	Replicas   int    `json:"replicas"`
	Image      string `json:"image"`
	// Node is an id in the swarm.
	Node string `json:"node"`
	// MemoryMb is 0 for no limit.
	MemoryMb         int64             `json:"memoryMb"`
	Init             bool              `json:"init"`
	Entrypoint       []string          `json:"entrypoint"`
	Command          []string          `json:"command"`
	WorkingDirectory string            `json:"workingDirectory"`
	User             string            `json:"user"`
	Groups           []string          `json:"groups"`
	Environment      map[string]string `json:"environment"`
	// Labels are the service's, ContainerLabels those of its containers.
	Labels          map[string]string   `json:"labels"`
	ContainerLabels map[string]string   `json:"containerLabels"`
	Capabilities    []string            `json:"capabilities"`
	Sysctls         map[string]string   `json:"sysctls"`
	Networks        []ServiceNetwork    `json:"networks"`
	DNS             *ServiceDNS         `json:"dns"`
	Ports           []ServicePort       `json:"ports"`
	Volumes         []ServiceVolume     `json:"volumes"`
	Binds           []ServiceBind       `json:"binds"`
	Project         string              `json:"project,omitempty"`
	Component       string              `json:"component,omitempty"`
	Directories     []ServiceDirectory  `json:"directories,omitempty"`
	SecretFiles     []ServiceSecretFile `json:"secretFiles"`
	// Health is nil for that of the image.
	Health           *ServiceHealth  `json:"health"`
	Update           ServiceUpdate   `json:"update"`
	StopGraceSeconds int             `json:"stopGraceSeconds"`
	TimeoutSeconds   int             `json:"timeoutSeconds"`
	Volatile         ServiceVolatile `json:"volatile"`
}

// ServiceNetwork is an overlay network by its name.
type ServiceNetwork struct {
	Name    string   `json:"name"`
	Aliases []string `json:"aliases"`
	// Create is nil when it has to be there.
	Create *ServiceNetworkCreate `json:"create"`
}

// ServiceNetworkCreate is how a missing network is made.
type ServiceNetworkCreate struct {
	Encrypted bool              `json:"encrypted"`
	Subnet    string            `json:"subnet"` // "" lets Docker choose
	Labels    map[string]string `json:"labels"`
}

// ServiceDNS has either servers or a resolver.
type ServiceDNS struct {
	Servers  []string         `json:"servers"`
	Resolver *ServiceResolver `json:"resolver"`
}

// ServiceResolver is the address of a service in a network, both by their names in Docker.
type ServiceResolver struct {
	Service string `json:"service"`
	Network string `json:"network"`
}

// ServicePort is one that is published.
type ServicePort struct {
	Target    int    `json:"target"`
	Published int    `json:"published"` // 0 lets Swarm choose
	Protocol  string `json:"protocol"`  // tcp, udp or sctp
	Mode      string `json:"mode"`      // ingress or host
}

// ServiceVolume is a volume by its name in Docker.
type ServiceVolume struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly"`
}

// ServiceBind is a path of the machine.
type ServiceBind struct {
	Source   string `json:"source"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly"`
}

// ServiceDirectory is a managed host directory under /srv/<project>/<component>/<name>.
type ServiceDirectory struct {
	Name     string `json:"name"`
	Source   string `json:"source"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly"`
	Shared   bool   `json:"shared"`
	Cache    bool   `json:"cache,omitempty"`
}

// ServiceSecretFile is a Docker secret as a file. Its content is in Sealed.
type ServiceSecretFile struct {
	Secret string            `json:"secret"`
	Path   string            `json:"path"` // below /run/secrets/
	Mode   uint32            `json:"mode"`
	UID    string            `json:"uid"`
	GID    string            `json:"gid"`
	Labels map[string]string `json:"labels"`
	// Existing: the request had no content, so the secret has to be there.
	Existing bool `json:"existing"`
}

// ServiceHealth is a check in the place of the image's.
type ServiceHealth struct {
	Command            string `json:"command"` // for the shell
	IntervalSeconds    int    `json:"intervalSeconds"`
	TimeoutSeconds     int    `json:"timeoutSeconds"`
	Retries            int    `json:"retries"`
	StartPeriodSeconds int    `json:"startPeriodSeconds"`
}

// ServiceUpdate is how tasks are replaced.
type ServiceUpdate struct {
	Order          string `json:"order"` // start-first or stop-first
	MonitorSeconds int    `json:"monitorSeconds"`
}

// ServiceVolatile names what differs in every version and means nothing to the program.
type ServiceVolatile struct {
	Environment     []string `json:"environment"`
	ContainerLabels []string `json:"containerLabels"`
}

// UnmarshalJSON fills in the defaults.
func (d *ServiceDefinition) UnmarshalJSON(raw []byte) error {
	type plain ServiceDefinition
	p := plain{Replicas: 1, Update: ServiceUpdate{Order: "stop-first", MonitorSeconds: 5}, StopGraceSeconds: 10, TimeoutSeconds: 180}
	err := json.Unmarshal(raw, &p)
	*d = ServiceDefinition(p)
	return err
}

// UnmarshalJSON fills in the defaults.
func (p *ServicePort) UnmarshalJSON(raw []byte) error {
	type plain ServicePort
	v := plain{Protocol: "tcp", Mode: "ingress"}
	err := json.Unmarshal(raw, &v)
	*p = ServicePort(v)
	return err
}

// UnmarshalJSON fills in the defaults.
func (f *ServiceSecretFile) UnmarshalJSON(raw []byte) error {
	type plain ServiceSecretFile
	v := plain{Mode: 0o444, UID: "0", GID: "0"}
	err := json.Unmarshal(raw, &v)
	*f = ServiceSecretFile(v)
	return err
}

// UnmarshalJSON fills in the defaults.
func (h *ServiceHealth) UnmarshalJSON(raw []byte) error {
	type plain ServiceHealth
	v := plain{IntervalSeconds: 30, TimeoutSeconds: 30, Retries: 3}
	err := json.Unmarshal(raw, &v)
	*h = ServiceHealth(v)
	return err
}

var (
	// Docker takes no dot in the name of a service, but the control service does. It is Docker that refuses it, as one bad name here would be the end of the whole list.
	serviceNameForm = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_.-]{0,61}[a-zA-Z0-9])?$`)
	secretNameForm  = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_.-]{0,62}[a-zA-Z0-9])?$`)
	swarmIDForm     = regexp.MustCompile(`^[0-9A-Za-z_-]{1,64}$`)
	capabilityForm  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	numberForm      = regexp.MustCompile(`^[0-9]{1,10}$`)
)

func (s *WantedService) check() error {
	switch {
	case s.Generation < 1 || s.Generation > maxRevision:
		return fmt.Errorf("its generation is %d", s.Generation)
	case s.Wanted != WantedRunning && s.Wanted != WantedEnded && s.Wanted != WantedReleased:
		return fmt.Errorf("it is wanted %.80q", s.Wanted)
	case s.Name != "" && !serviceNameForm.MatchString(s.Name):
		return fmt.Errorf("its name is %.80q", s.Name)
	}
	if s.Wanted != WantedRunning {
		return nil
	}
	switch {
	case !slices.Contains([]string{OperationDeploy, OperationRestart, OperationScale, OperationTakeover}, s.Operation):
		return fmt.Errorf("its operation is %.80q", s.Operation)
	case !printable(s.Consumer, 1, 512):
		return fmt.Errorf("its consumer is %.80q", s.Consumer)
	case s.Name == "" && s.Operation != OperationTakeover:
		return errors.New("it has no name")
	case s.Operation == OperationTakeover && !printable(s.Application, 1, 255):
		return fmt.Errorf("it is to be taken over from the application %.80q", s.Application)
	case s.Operation == OperationDeploy && s.Definition == nil:
		return errors.New("it has no definition")
	case s.Replicas == nil && s.Operation != OperationTakeover:
		return errors.New("its replicas are missing")
	case s.Replicas != nil && (*s.Replicas < 0 || *s.Replicas > 1<<20): // one that was taken over may have more than can be asked for
		return fmt.Errorf("it has %d replicas", *s.Replicas)
	case len(s.DataNodes) > maxEntries || slices.ContainsFunc(s.DataNodes, func(n string) bool { return !swarmIDForm.MatchString(n) }):
		return errors.New("its data is on nodes that are none")
	}
	if err := checkSealed(s.SecretNames, s.Sealed, s.SealedFor); err != nil {
		return err
	}
	if s.Definition == nil {
		return nil
	}
	if s.Definition.Name != s.Name && s.Name != "" {
		return fmt.Errorf("its definition is of %.80q", s.Definition.Name)
	}
	return s.Definition.check()
}

func (d *ServiceDefinition) check() error {
	if !serviceNameForm.MatchString(d.Name) {
		return fmt.Errorf("the name in its definition is %.80q", d.Name)
	}
	if !image(d.Image) {
		return fmt.Errorf("its image is %.80q", d.Image)
	}
	if !printable(d.Consumer, 0, 512) || !printable(d.Swarm, 0, 255) || !printable(d.Deployment, 0, 200) || d.Node != "" && !swarmIDForm.MatchString(d.Node) {
		return fmt.Errorf("its definition is of %.80q, for the swarm %.80q, the deployment %.80q and the node %.80q", d.Consumer, d.Swarm, d.Deployment, d.Node)
	}
	if d.Replicas < 0 || d.Replicas > maxReplicas || d.MemoryMb != 0 && (d.MemoryMb < 4 || d.MemoryMb > 1<<20) {
		return fmt.Errorf("its definition has %d replicas with %d MiB", d.Replicas, d.MemoryMb)
	}
	for _, list := range [][]string{d.Entrypoint, d.Command, d.Groups} {
		if len(list) > maxEntries || slices.ContainsFunc(list, func(t string) bool { return !text(t) }) {
			return errors.New("its command or its groups break a limit")
		}
	}
	if d.WorkingDirectory != "" && !absolute(d.WorkingDirectory) || len(d.User) > 256 || !text(d.User) {
		return fmt.Errorf("it works in %.80q as %.80q", d.WorkingDirectory, d.User)
	}
	for what, m := range map[string]map[string]string{"variable": d.Environment, "label": d.Labels, "container label": d.ContainerLabels, "sysctl": d.Sysctls} {
		if err := checkWords(what, m); err != nil {
			return err
		}
	}
	if len(d.Capabilities) > maxEntries || slices.ContainsFunc(d.Capabilities, func(c string) bool { return !capabilityForm.MatchString(c) }) {
		return errors.New("its capabilities break a limit")
	}
	if len(d.Networks) > maxEntries || len(d.Ports) > maxEntries || len(d.Volumes) > maxEntries || len(d.Binds) > maxEntries || len(d.Directories) > maxEntries || len(d.SecretFiles) > maxEntries {
		return errors.New("it has too many networks, ports, volumes, binds, directories or secret files")
	}
	for _, n := range d.Networks {
		if err := n.check(); err != nil {
			return err
		}
	}
	if err := d.DNS.check(); err != nil {
		return err
	}
	for _, p := range d.Ports {
		if p.Target < 1 || p.Target > 65535 || p.Published < 0 || p.Published > 65535 || !slices.Contains([]string{"tcp", "udp", "sctp"}, p.Protocol) || p.Mode != "ingress" && p.Mode != "host" {
			return fmt.Errorf("it publishes %d as %d, %.80q and %.80q", p.Target, p.Published, p.Protocol, p.Mode)
		}
	}
	for _, v := range d.Volumes {
		// A name with a slash would be a directory of the machine, and one with nodes- that of a container.
		if !dockerNameForm.MatchString(v.Name) || strings.HasPrefix(v.Name, "nodes-") || !absolute(v.Path) {
			return fmt.Errorf("its volume %.80q is at %.80q", v.Name, v.Path)
		}
	}
	for _, b := range d.Binds {
		if !absolute(b.Source) || !absolute(b.Path) {
			return fmt.Errorf("it has the path %.80q of the machine at %.80q", b.Source, b.Path)
		}
	}
	for _, dir := range d.Directories {
		if dir.Name == "" || len(dir.Name) > 128 || strings.ContainsAny(dir.Name, "/\x00") || dir.Name == "." || dir.Name == ".." ||
			!absolute(dir.Source) || !strings.HasPrefix(dir.Source, "/srv/") || !absolute(dir.Path) {
			return fmt.Errorf("it has the directory %.80q (%.80q) at %.80q", dir.Name, dir.Source, dir.Path)
		}
	}
	for _, f := range d.SecretFiles {
		if !secretNameForm.MatchString(f.Secret) || f.Path == "" || len(f.Path) > maxPath || strings.HasPrefix(f.Path, "/") || !text(f.Path) || slices.Contains(strings.Split(f.Path, "/"), "..") ||
			f.Mode > 0o777 || !numberForm.MatchString(f.UID) || !numberForm.MatchString(f.GID) {
			return fmt.Errorf("its secret %.80q is at %.80q, with the mode %d for %.80q and %.80q", f.Secret, f.Path, f.Mode, f.UID, f.GID)
		}
		if err := checkWords("label of a secret", f.Labels); err != nil {
			return err
		}
	}
	if h := d.Health; h != nil {
		if h.Command == "" || len(h.Command) > maxPath || !text(h.Command) || !within(h.IntervalSeconds, 1, maxSeconds) || !within(h.TimeoutSeconds, 1, maxSeconds) || !within(h.Retries, 1, 100) ||
			!within(h.StartPeriodSeconds, 0, maxSeconds) {
			return errors.New("its health check breaks a limit")
		}
	}
	if u := d.Update; u.Order != "start-first" && u.Order != "stop-first" || !within(u.MonitorSeconds, 0, maxSeconds) || !within(d.StopGraceSeconds, 0, maxSeconds) || !within(d.TimeoutSeconds, 1, maxSeconds) {
		return fmt.Errorf("it is updated %.80q, watched for %d s, has %d s to stop and %d s to start", u.Order, u.MonitorSeconds, d.StopGraceSeconds, d.TimeoutSeconds)
	}
	if len(d.Volatile.Environment) > maxEntries || len(d.Volatile.ContainerLabels) > maxEntries {
		return errors.New("it has too many volatile names")
	}
	return nil
}

func within(n, least, most int) bool { return n >= least && n <= most }

func checkWords(what string, m map[string]string) error {
	if len(m) > maxEntries {
		return fmt.Errorf("it has %d of the kind %s", len(m), what)
	}
	for name, value := range m {
		if !variable(name) || !text(value) || strings.HasPrefix(name, OwnLabels) {
			return fmt.Errorf("its %s %.80q breaks a limit", what, name)
		}
	}
	return nil
}

func (n ServiceNetwork) check() error {
	if !dockerNameForm.MatchString(n.Name) || n.Name == "host" || n.Name == "none" {
		return fmt.Errorf("its network is %.80q", n.Name)
	}
	if len(n.Aliases) > maxEntries || slices.ContainsFunc(n.Aliases, func(a string) bool { return !dockerNameForm.MatchString(a) }) {
		return fmt.Errorf("its names in the network %s break a limit", n.Name)
	}
	if n.Create == nil {
		return nil
	}
	if n.Create.Subnet != "" {
		if _, err := netip.ParsePrefix(n.Create.Subnet); err != nil {
			return fmt.Errorf("the subnet of its network %s is %.80q", n.Name, n.Create.Subnet)
		}
	}
	return checkWords("label of a network", n.Create.Labels)
}

func (d *ServiceDNS) check() error {
	if d == nil {
		return nil
	}
	if (len(d.Servers) == 0) == (d.Resolver == nil) || len(d.Servers) > maxEntries {
		return errors.New("its dns has neither servers nor a resolver, or both, or too many")
	}
	for _, s := range d.Servers {
		if _, err := netip.ParseAddr(s); err != nil {
			return fmt.Errorf("its DNS server is %.80q", s)
		}
	}
	if r := d.Resolver; r != nil && (!serviceNameForm.MatchString(r.Service) || !dockerNameForm.MatchString(r.Network)) {
		return fmt.Errorf("its resolver is %.80q in %.80q", r.Service, r.Network)
	}
	return nil
}

// TaskContainer is the container of a task of Swarm on this node.
type TaskContainer struct {
	ID          string `json:"id"`
	Task        string `json:"task"`
	State       string `json:"state"`  // Docker's word
	Health      string `json:"health"` // none, starting, healthy or unhealthy
	ExitCode    *int   `json:"exitCode"`
	OutOfMemory bool   `json:"outOfMemory"`
}

// ReportedSwarm is what a manager says of its swarm.
type ReportedSwarm struct {
	ID       string              `json:"id"`
	Managers int                 `json:"managers"`
	Nodes    []ReportedSwarmNode `json:"nodes"`
	// UpstreamDNS are the DNS servers of this machine.
	UpstreamDNS []string `json:"upstreamDns"`
	// Revision is the last wanted list of which everything was carried out that ends services, 0 for none.
	Revision  int64              `json:"revision"`
	Unmanaged []UnmanagedService `json:"unmanaged"`
	Services  []ReportedService  `json:"services"`
	// Abilities are filled in when it is sent.
	Abilities []string `json:"abilities"`
}

// ReportedSwarmNode is a machine of the swarm, in Docker's words.
type ReportedSwarmNode struct {
	ID           string `json:"id"`
	Hostname     string `json:"hostname"`
	Role         string `json:"role"`
	State        string `json:"state"`
	Availability string `json:"availability"`
	// ChangedAt is when Docker last changed anything of it.
	ChangedAt *time.Time `json:"changedAt"`
}

// UnmanagedService is one that can be taken over.
type UnmanagedService struct {
	Name        string `json:"name"`
	Application string `json:"application"`
	Image       string `json:"image"`
	// Live is as in ReportedService.
	Live *ServiceLive `json:"live"`
}

// MaxServiceLive is the largest ServiceLive that the control service takes, in bytes of JSON.
const MaxServiceLive = 16 << 10

// ServiceLive is what Swarm has of a service now, whichever generation that is. Nothing of it can be a secret: it has neither the environment nor its names, no command, no mounts, and
// of the labels only those that Labels names.
type ServiceLive struct {
	// Labels are those that begin with PlatformLabels.
	Labels map[string]string `json:"labels"`
	Image  string            `json:"image"`
	// Replicas is nil for a global service.
	Replicas *int          `json:"replicas"`
	Ports    []LivePort    `json:"ports"`
	Networks []LiveNetwork `json:"networks"`
	DNS      []string      `json:"dns"`
	Mounts   []LiveMount   `json:"mounts,omitempty"`
	// UpdatedAt is when Docker last changed the service.
	UpdatedAt *time.Time `json:"updatedAt"`
}

// LiveMount is a volume or bind mount of a service.
type LiveMount struct {
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly"`
}

// PlatformLabels is what the labels of a service begin with that ServiceLive has.
const PlatformLabels = "qits.platform.deployments."

// LivePort is a port that a service publishes. Published is nil when Docker chose it and does not say which it is.
type LivePort struct {
	Published *int   `json:"published"`
	Target    int    `json:"target"`
	Protocol  string `json:"protocol"`
	Mode      string `json:"mode"`
}

// LiveNetwork is a network of a service. Name is nil when it could not be read, and Address, the virtual one of the service there, when it has none.
type LiveNetwork struct {
	Name    *string `json:"name"`
	Address *string `json:"address"`
}

// The states of a service that an agent reports. StatePulling, StateRunning, StateStopped and StateGone are those of a container too.
const (
	StateUpdating    = "updating"
	StateRollingBack = "rolling-back"
	StateDegraded    = "degraded"
)

// ReportedService is a service as it is. A nil field is not known, or does not apply.
type ReportedService struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Consumer   *string        `json:"consumer"`
	Generation int64          `json:"generation"`
	State      string         `json:"state"`
	Problem    *string        `json:"problem"`
	Image      string         `json:"image"`
	Replicas   int            `json:"replicas"`
	Running    int            `json:"running"`
	Update     *ServiceStatus `json:"update"`
	// InspectHash is the SHA-256 of the inspect document that the agent would send now.
	InspectHash *string        `json:"inspectHash"`
	Tasks       []ReportedTask `json:"tasks"`
	// Result is there from the beginning of a generation until the list has it as settled.
	Result *ServiceResult `json:"result"`
	// Live is nil when it is not known.
	Live *ServiceLive `json:"live"`
}

// ServiceStatus is Docker's UpdateStatus.
type ServiceStatus struct {
	State     string     `json:"state"`
	StartedAt *time.Time `json:"startedAt"`
	Message   *string    `json:"message"`
}

// ReportedTask is a task, in Docker's words.
type ReportedTask struct {
	ID         string     `json:"id"`
	Slot       int        `json:"slot"`
	NodeID     *string    `json:"nodeId"`
	Wanted     string     `json:"wanted"`
	State      string     `json:"state"`
	Since      *time.Time `json:"since"`
	Error      *string    `json:"error"`
	ExitCode   *int       `json:"exitCode"`
	Image      string     `json:"image"`
	Container  *string    `json:"container"`
	Deployment *string    `json:"deployment"`
}

// What became of a generation. That one was superseded is said by the control service alone.
const (
	OutcomePending    = "pending"
	OutcomeHealthy    = "healthy"
	OutcomeRolledBack = "rolled-back"
	OutcomeFailed     = "failed"
)

// Why a generation failed, for programs.
const (
	ReasonImageMissing    = "image-missing"
	ReasonRegistryRefused = "registry-refused"
	ReasonPullFailed      = "pull-failed"
	ReasonSecretsLost     = "secrets-lost"
	ReasonNotFound        = "not-found"
	ReasonRefused         = "refused"
	ReasonUnhealthy       = "unhealthy"
	ReasonTimeout         = "timeout"
)

// ServiceResult is what became of a generation.
type ServiceResult struct {
	Generation int64  `json:"generation"`
	Outcome    string `json:"outcome"`
	// Kept: the tasks of the version before run on.
	Kept    bool    `json:"kept"`
	Reason  *string `json:"reason"`
	Problem *string `json:"problem"`
	// FailedTasks are at most MaxFailedTasks, the newest first.
	FailedTasks []FailedTask `json:"failedTasks"`
	ImageDigest *string      `json:"imageDigest"`
	At          *time.Time   `json:"at"` // when it was decided
	// HealthySince is since when all tasks are of this generation and healthy, also while Swarm still watches them. Nil while they are not, and after a failure.
	HealthySince *time.Time `json:"healthySince,omitempty"`
	// ImageLocal: the registry did not give the image, and the one that the node had was used. Nil until there is one.
	ImageLocal *bool `json:"imageLocal,omitempty"`
}

const (
	// MaxFailedTasks is how many the service takes, and MaxTaskLog how many bytes of the log of each it keeps.
	MaxFailedTasks = 3
	MaxTaskLog     = 6 << 10
)

// FailedTask is a task that failed, with the end of its output.
type FailedTask struct {
	ID       string  `json:"id"`
	NodeID   *string `json:"nodeId"`
	State    string  `json:"state"`
	Error    *string `json:"error"`
	ExitCode *int    `json:"exitCode"`
	Log      *string `json:"log"`
}

func list[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// whole gives the swarm with [] instead of null, and leaves the caller's as it is: the runner may be reading it.
func (s *ReportedSwarm) whole() *ReportedSwarm {
	if s == nil {
		return nil
	}
	w := *s
	w.Abilities = Abilities()
	w.Nodes, w.UpstreamDNS, w.Unmanaged, w.Services = list(w.Nodes), list(w.UpstreamDNS), list(w.Unmanaged), append([]ReportedService{}, w.Services...)
	for i := range w.Services {
		one := &w.Services[i]
		one.Tasks = list(one.Tasks)
		if one.Result != nil {
			r := *one.Result
			r.FailedTasks = list(r.FailedTasks)
			one.Result = &r
		}
	}
	return &w
}

// PutServiceInspect sends the inspect document of a service, without any secret, and its hash as the report has it.
func (c *Client) PutServiceInspect(ctx context.Context, service, hash string, document []byte) error {
	if len(document) > MaxServiceInspect {
		return ErrTooLarge
	}
	header := http.Header{"Content-Type": {"application/json"}, InspectHash: {hash}}
	body := func(time.Time) ([]byte, error) { return document, nil }
	_, _, err := c.signed(ctx, http.MethodPut, servicesPath+"/"+url.PathEscape(service)+"/inspect", body, header, 0, http.StatusNoContent)
	return err
}
