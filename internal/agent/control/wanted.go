package control

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	// maxWanted is the largest wanted list that is read.
	maxWanted = 16 << 20

	maxContainers = 10000
	maxRemovals   = 10000
	maxQuestions  = 1000
	maxEntries    = 1000 // of a list or a map in a request
	maxPath       = 4096
)

// What a container is wanted to be.
const (
	WantedRunning = "running"
	WantedStopped = "stopped"
	WantedEnded   = "ended"
)

// What a removal is of.
const (
	RemoveContainer = "container"
	RemoveVolume    = "volume"
)

// WantedList is what the control service wants of the containers of a node and of the services of its swarm, checked: every field can be used as it is. Of a
// container that is wanted ended only the id, the generation and the time to stop are checked.
type WantedList struct {
	Version    int               `json:"version"`
	Revision   int64             `json:"revision"`
	Network    ContainerNetwork  `json:"network"`
	Containers []WantedContainer `json:"containers"`
	// Services are nil from a control service that knows none, and empty for a node that is not the acting manager of a swarm.
	Services []WantedService `json:"services"`
	Removals []Removal       `json:"removals"`
	Logs     []LogQuestion   `json:"logs"`
	// ServiceLogs are the questions about the logs of swarm services. One that cannot be answered is left out.
	ServiceLogs []ServiceLogQuestion `json:"-"`
	// Comparisons are the questions about definitions. One that cannot be answered is left out.
	Comparisons []ServiceQuestion `json:"-"`
	// NewSwarm is nil unless this node is to become the only manager of a new swarm, and from a control service that knows none.
	NewSwarm *WantedSwarm `json:"newSwarm"`
	// Shares are the networks of its swarm that this node shares, one for now. One that cannot be is left out.
	Shares []SharedNetwork `json:"-"`
	// Cleanup is nil from a control service that knows none, and when it cannot be used: nothing is cleaned then.
	Cleanup *WantedCleanup `json:"cleanup,omitempty"`
	// Mirror is nil for a node that was never switched, and from a service of before.
	Mirror *WantedMirror `json:"mirror,omitempty"`
	// BackupStore is non-nil only when this node is configured as the backup store host.
	BackupStore *WantedBackupStore `json:"backupStore,omitempty"`
	// Terminals are the interactive sessions waiting for the agent stream. Left out when none.
	Terminals []WantedTerminal `json:"-"`
	// WatchUntil is until when somebody looks at what containers use, by the service's clock. Zero: nobody does.
	WatchUntil time.Time `json:"-"`
}

// ContainerNetwork is the node's own Docker network for containers. Its id is that of the node.
type ContainerNetwork struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// WantedContainer is a container that has its place on this node.
type WantedContainer struct {
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
	Wanted     string `json:"wanted"`
	Consumer   string `json:"consumer"`
	MemoryMb   int64  `json:"memoryMb"`
	// MemoryChange is the number of the last change of MemoryMb, 0 from a control service that has none.
	MemoryChange int64         `json:"memoryChange"`
	Spec         ContainerSpec `json:"spec"`
	// SecretNames are the variables in Sealed, which is sealed with the public key SealedFor. Both are nil without secrets.
	SecretNames []string `json:"secretNames"`
	Sealed      *string  `json:"sealed"`
	SealedFor   *string  `json:"sealedFor"`
}

// ContainerSpec is the request, without its secrets.
type ContainerSpec struct {
	Image            string            `json:"image"`
	Entrypoint       []string          `json:"entrypoint"`
	Command          []string          `json:"command"`
	WorkingDirectory string            `json:"workingDirectory"`
	User             string            `json:"user"`
	Groups           []string          `json:"groups"`
	Environment      map[string]string `json:"environment"`
	// Network is that of the request, "" for the node's own.
	Network            string        `json:"network"`
	Devices            []string      `json:"devices"`
	Restart            RestartPolicy `json:"restart"`
	Init               bool          `json:"init"`
	SharedMemoryMb     int64         `json:"sharedMemoryMb"`
	StopTimeoutSeconds *int          `json:"stopTimeoutSeconds"` // never nil in a checked list
	DropCapabilities   bool          `json:"dropCapabilities"`
	NoNewPrivileges    bool          `json:"noNewPrivileges"`
	ImageBuilds        bool          `json:"imageBuilds"`
	// ProcessSandbox is only with ImageBuilds.
	ProcessSandbox    bool    `json:"processSandbox"`
	KeepOnPullFailure bool    `json:"keepOnPullFailure"`
	SwapMb            int64   `json:"swapMb"` // beside the memory
	Tmpfs             []Tmpfs `json:"tmpfs"`
	Volumes           []Mount `json:"volumes"`
	SharedVolumes     []Mount `json:"sharedVolumes"`
	// Directories are nil from a control service that knows none.
	Directories []Directory `json:"directories"`
}

// RestartPolicy is Docker's.
type RestartPolicy struct {
	Policy         string `json:"policy"` // no, on-failure, unless-stopped or always
	MaximumRetries int    `json:"maximumRetries"`
}

// Mount is a volume in a container. The same volume can be mounted several times.
type Mount struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// DockerName is the volume's name in Docker. A shared volume has its Name.
	DockerName string  `json:"dockerName"`
	Path       string  `json:"path"`
	ReadOnly   bool    `json:"readOnly"`
	Subpath    *string `json:"subpath"`
}

// Directory is one of the machine in a container. It is below /srv/<project>, and belongs to no container.
type Directory struct {
	Source   string `json:"source"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly"`
	// Create lets Docker make it when it is missing. Without it that is a failure.
	Create bool `json:"create"`
	// Managed is true for /srv/<project>/<component>/<name> directories created safely by the agent with O_NOFOLLOW and initial ownership.
	Managed bool `json:"managed,omitempty"`
	// Cache writes CACHEDIR.TAG inside the directory so restic --exclude-caches skips it.
	Cache bool `json:"cache,omitempty"`
}

// Tmpfs is a directory in memory.
type Tmpfs struct {
	Path   string `json:"path"`
	SizeMb int64  `json:"sizeMb"`
}

// Removal is of something that nobody has a place for any more.
type Removal struct {
	Kind string `json:"kind"`
	ID   string `json:"id"` // that of the label, which anybody can have written
}

// LogQuestion is a page of logs that somebody waits for.
type LogQuestion struct {
	ID        string  `json:"id"`
	Container string  `json:"container"`
	Cursor    *string `json:"cursor"`
	Limit     int     `json:"limit"`
}

var (
	uuidForm       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	volumeForm     = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
	dockerNameForm = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)
	builderForm    = regexp.MustCompile(`^0*[1-9][0-9]*(:[0-9]+)?$`)
)

var devices = []string{"/dev/kvm", "/dev/fuse", "/dev/net/tun"}

// ParseWanted reads the wanted list for the node with this id. It refuses a list as a whole when it is of another version,
// lacks a field or breaks a limit. The service has checked each request already. What is checked again is what would give a
// container more of the machine than anybody can ask for.
func ParseWanted(raw []byte, node string) (*WantedList, error) {
	l, err := parseWanted(raw, node)
	if err != nil {
		return nil, fmt.Errorf("the list of containers cannot be used: %w", err)
	}
	return l, nil
}

func parseWanted(raw []byte, node string) (*WantedList, error) {
	if len(raw) > maxWanted {
		return nil, fmt.Errorf("it has more than %d bytes", maxWanted)
	}
	var doc struct {
		Version     int                `json:"version"`
		Revision    *int64             `json:"revision"`
		Network     *ContainerNetwork  `json:"network"`
		Containers  *[]WantedContainer `json:"containers"`
		Services    []WantedService    `json:"services"`
		Removals    *[]Removal         `json:"removals"`
		Logs        *[]LogQuestion     `json:"logs"`
		ServiceLogs json.RawMessage    `json:"serviceLogs"`
		NewSwarm    *WantedSwarm       `json:"newSwarm"`
		Shares      []json.RawMessage  `json:"shares"`
		Compare     json.RawMessage    `json:"comparisons"`
		Cleanup     json.RawMessage    `json:"cleanup"`
		Mirror      json.RawMessage    `json:"mirror"`
		BackupStore json.RawMessage    `json:"backupStore"`
		Terminals   json.RawMessage    `json:"terminals"`
		WatchUntil  json.RawMessage    `json:"watchUntil"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc.Version != 1 {
		return nil, fmt.Errorf("its version is %d, not 1", doc.Version)
	}
	if doc.Revision == nil || doc.Network == nil || doc.Containers == nil || doc.Removals == nil || doc.Logs == nil {
		return nil, errors.New("its revision, network, containers, removals or logs are missing")
	}
	l := &WantedList{Version: 1, Revision: *doc.Revision, Network: *doc.Network, Containers: *doc.Containers, Services: doc.Services, Removals: *doc.Removals, Logs: *doc.Logs, ServiceLogs: serviceLogQuestions(doc.ServiceLogs), NewSwarm: doc.NewSwarm, Shares: sharedNetworks(doc.Shares), Cleanup: parseCleanup(doc.Cleanup), Mirror: parseMirror(doc.Mirror), BackupStore: parseBackupStore(doc.BackupStore),
		Comparisons: serviceQuestions(doc.Compare), Terminals: parseTerminals(doc.Terminals)}
	_ = json.Unmarshal(doc.WatchUntil, &l.WatchUntil) // one that cannot be read keeps nothing back
	if l.Revision < 0 || l.Revision > maxRevision {
		return nil, fmt.Errorf("its revision is %d", l.Revision)
	}
	if l.Network.ID != node {
		return nil, errors.New("it is for another node")
	}
	if !dockerNameForm.MatchString(l.Network.Name) || hostNetwork(l.Network.Name) {
		return nil, fmt.Errorf("its network is %.80q", l.Network.Name)
	}
	if len(l.Containers) > maxContainers || len(l.Services) > maxServices || len(l.Removals) > maxRemovals || len(l.Logs) > maxQuestions {
		return nil, fmt.Errorf("it has %d containers, %d services, %d removals and %d questions about logs", len(l.Containers), len(l.Services), len(l.Removals), len(l.Logs))
	}
	seen := map[string]bool{}
	for i := range l.Containers {
		c := &l.Containers[i]
		if !uuidForm.MatchString(c.ID) || seen[c.ID] {
			return nil, fmt.Errorf("a container has the id %.80q, or that is in it twice", c.ID)
		}
		seen[c.ID] = true
		if err := c.check(); err != nil {
			return nil, fmt.Errorf("the container %s: %w", c.ID, err)
		}
	}
	clear(seen)
	for i := range l.Services {
		s := &l.Services[i]
		if !uuidForm.MatchString(s.ID) || seen[s.ID] {
			return nil, fmt.Errorf("a service has the id %.80q, or that is in it twice", s.ID)
		}
		seen[s.ID] = true
		if err := s.check(); err != nil {
			return nil, fmt.Errorf("the service %s: %w", s.ID, err)
		}
	}
	for _, r := range l.Removals {
		if !printable(r.ID, 1, 255) || r.Kind != RemoveContainer && r.Kind != RemoveVolume && r.Kind != RemoveService {
			return nil, fmt.Errorf("a removal is of the %.80q %.80q", r.Kind, r.ID)
		}
	}
	for _, q := range l.Logs {
		if !idForm.MatchString(q.ID) || !uuidForm.MatchString(q.Container) || q.Limit < 1 || q.Limit > 1000 || q.Cursor != nil && len(*q.Cursor) > 1024 {
			return nil, fmt.Errorf("the question %.80q asks for %d lines of the container %.80q", q.ID, q.Limit, q.Container)
		}
	}
	if l.NewSwarm != nil {
		if err := l.NewSwarm.check(); err != nil {
			return nil, err
		}
	}
	return l, nil
}

func (c *WantedContainer) check() error {
	switch {
	case c.Generation < 1 || c.Generation > maxRevision:
		return fmt.Errorf("its generation is %d", c.Generation)
	case c.Wanted != WantedRunning && c.Wanted != WantedStopped && c.Wanted != WantedEnded:
		return fmt.Errorf("it is wanted %.80q", c.Wanted)
	}
	if s := &c.Spec; s.StopTimeoutSeconds == nil {
		ten := 10
		s.StopTimeoutSeconds = &ten
	}
	if t := *c.Spec.StopTimeoutSeconds; t < 0 || t > 300 {
		return fmt.Errorf("it has %d s to stop", t)
	}
	if c.Wanted == WantedEnded {
		return nil
	}
	switch {
	case !printable(c.Consumer, 1, 512):
		return fmt.Errorf("its consumer is %.80q", c.Consumer)
	case c.MemoryMb < 16 || c.MemoryMb > 1<<20:
		return fmt.Errorf("its memory is %d MiB", c.MemoryMb)
	case len(c.SecretNames) > 0 && c.Sealed == nil:
		return fmt.Errorf("it has %d secrets, and they are missing", len(c.SecretNames))
	}
	if err := checkSealed(c.SecretNames, c.Sealed, c.SealedFor); err != nil {
		return err
	}
	return c.Spec.check()
}

func checkSealed(names []string, sealed, sealedFor *string) error {
	switch {
	case (sealed == nil) != (sealedFor == nil):
		return errors.New("its secrets are sealed for nobody, or the key is for nothing")
	case len(names) > maxEntries:
		return fmt.Errorf("it has %d secrets", len(names))
	}
	if sealed != nil {
		// The values are not shown: they are secrets.
		if _, err := base64.StdEncoding.Strict().DecodeString(*sealed); err != nil {
			return errors.New("its secrets are no base64")
		}
		if key, err := base64.StdEncoding.Strict().DecodeString(*sealedFor); err != nil || len(key) != 32 {
			return errors.New("its secrets are sealed for what is no key")
		}
	}
	for _, name := range names {
		if !variable(name) || strings.Contains(name, ",") { // the label that names them has commas in between
			return fmt.Errorf("a secret is called %.80q", name)
		}
	}
	return nil
}

func image(name string) bool {
	return printable(name, 1, 1024) && !strings.ContainsFunc(name, unicode.IsSpace) && !strings.HasPrefix(name, "-")
}

func (s *ContainerSpec) check() error {
	if !image(s.Image) {
		return fmt.Errorf("its image is %.80q", s.Image)
	}
	for _, list := range [][]string{s.Entrypoint, s.Command, s.Groups} {
		if len(list) > maxEntries || slices.ContainsFunc(list, func(t string) bool { return !text(t) }) {
			return errors.New("its command or its groups break a limit")
		}
	}
	if s.WorkingDirectory != "" && !absolute(s.WorkingDirectory) || len(s.User) > 256 || !text(s.User) {
		return fmt.Errorf("it works in %.80q as %.80q", s.WorkingDirectory, s.User)
	}
	if len(s.Environment) > maxEntries {
		return fmt.Errorf("it has %d variables", len(s.Environment))
	}
	for name, value := range s.Environment {
		if !variable(name) || !text(value) {
			return fmt.Errorf("its variable %.80q breaks a limit", name)
		}
	}
	if s.Network != "" && (!dockerNameForm.MatchString(s.Network) || hostNetwork(s.Network)) {
		return fmt.Errorf("its network is %.80q", s.Network)
	}
	for _, d := range s.Devices {
		if !slices.Contains(devices, d) {
			return fmt.Errorf("it wants the device %.80q", d)
		}
	}
	switch s.Restart.Policy {
	case "":
		s.Restart.Policy = "no"
	case "no", "on-failure", "unless-stopped", "always":
	default:
		return fmt.Errorf("its restart policy is %.80q", s.Restart.Policy)
	}
	if s.Restart.MaximumRetries < 0 || s.SharedMemoryMb < 0 || s.SharedMemoryMb > 1<<20 {
		return fmt.Errorf("it is restarted %d times, with %d MiB of shared memory", s.Restart.MaximumRetries, s.SharedMemoryMb)
	}
	if s.ImageBuilds && (!builderForm.MatchString(s.User) || !s.DropCapabilities || s.NoNewPrivileges) {
		return errors.New("it builds images without what makes that safe")
	}
	if s.ProcessSandbox && !s.ImageBuilds {
		return errors.New("it wants a process sandbox and builds no images")
	}
	if s.SwapMb < 0 || s.SwapMb > 1<<20 {
		return fmt.Errorf("it may use %d MiB of swap", s.SwapMb)
	}
	if len(s.Tmpfs) > maxEntries {
		return fmt.Errorf("it has %d tmpfs", len(s.Tmpfs))
	}
	for _, m := range s.Tmpfs {
		if !absolute(m.Path) || m.SizeMb < 1 || m.SizeMb > 1<<20 {
			return fmt.Errorf("its tmpfs at %.80q has %d MiB", m.Path, m.SizeMb)
		}
	}
	if len(s.Volumes) > maxEntries || len(s.SharedVolumes) > maxEntries {
		return errors.New("it has too many volumes")
	}
	for i := range s.Volumes {
		m := &s.Volumes[i]
		if !volumeForm.MatchString(m.Name) || !strings.HasPrefix(m.DockerName, "nodes-") || !dockerNameForm.MatchString(m.DockerName) {
			return fmt.Errorf("its volume %.80q is called %.80q", m.Name, m.DockerName)
		}
		if err := m.check(); err != nil {
			return err
		}
	}
	for i := range s.SharedVolumes {
		m := &s.SharedVolumes[i]
		// A name with a slash would be a directory of the machine.
		if !dockerNameForm.MatchString(m.Name) || strings.HasPrefix(m.Name, "nodes-") || m.DockerName != "" && m.DockerName != m.Name {
			return fmt.Errorf("its shared volume is called %.80q", m.Name)
		}
		m.DockerName = m.Name
		if err := m.check(); err != nil {
			return err
		}
	}
	if len(s.Directories) > maxEntries {
		return fmt.Errorf("it has %d directories", len(s.Directories))
	}
	for i := range s.Directories {
		if err := s.Directories[i].check(); err != nil {
			return err
		}
	}
	return nil
}

// check does not know the project of the container: that the source is in that one is for the service to see.
func (d *Directory) check() error {
	if !absolute(d.Source) || path.Clean(d.Source) != d.Source || !strings.HasPrefix(d.Source, "/srv/") {
		return fmt.Errorf("it wants the directory %.80q", d.Source)
	}
	if d.Managed {
		parts := strings.Split(strings.TrimPrefix(d.Source, "/srv/"), "/")
		if len(parts) != 3 {
			return fmt.Errorf("its managed directory %.80q must have three segments below /srv/", d.Source)
		}
	}
	if !absolute(d.Path) {
		return fmt.Errorf("its directory %.80q has the path %.80q", d.Source, d.Path)
	}
	return nil
}

func (m *Mount) check() error {
	if m.Subpath != nil && *m.Subpath == "" {
		m.Subpath = nil
	}
	if !uuidForm.MatchString(m.ID) || !absolute(m.Path) {
		return fmt.Errorf("its volume %s has the id %.80q and the path %.80q", m.Name, m.ID, m.Path)
	}
	if p := m.Subpath; p != nil && (len(*p) > maxPath || strings.HasPrefix(*p, "/") || !text(*p) || slices.Contains(strings.Split(*p, "/"), "..")) {
		return fmt.Errorf("its volume %s is mounted from %.80q", m.Name, *p)
	}
	return nil
}

// hostNetwork reports whether Docker takes a name for something else than a network with that name.
func hostNetwork(name string) bool { return name == "host" || name == "none" || name == "container" }

func absolute(p string) bool { return strings.HasPrefix(p, "/") && len(p) <= maxPath && text(p) }

// variable is the name of an environment variable.
func variable(name string) bool {
	return name != "" && text(name) && !strings.Contains(name, "=")
}

func text(t string) bool { return !strings.ContainsRune(t, 0) }

func printable(t string, least, most int) bool {
	n := 0
	for _, r := range t {
		if n++; !unicode.IsPrint(r) {
			return false
		}
	}
	return n >= least && n <= most
}
