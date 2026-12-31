package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"
)

const containersPath = "/nodes/api/agent/containers"

const (
	// MaxInspect is the largest inspect document that the service takes, and MaxLogAnswer the largest answer about logs, both in
	// bytes of JSON.
	MaxInspect   = 256 << 10
	MaxLogAnswer = 1 << 20
	// InspectHash is the header with the hash of an inspect document, as the report has it.
	InspectHash = "Inspect-Hash"
)

// ErrTooLarge is of a document that the service would not take. It was not sent.
var ErrTooLarge = errors.New("the document is too large")

// ContainersReport is what the agent says of its Docker and of everything there that has a label of this network. It is
// whole each time.
type ContainersReport struct {
	AgentVersion string `json:"agentVersion"`
	// SealingKey is the public key that secrets for this node are sealed with, base64.
	SealingKey string `json:"sealingKey"`
	// Revision is the last wanted list whose removals were all carried out, 0 for none.
	Revision int64 `json:"revision"`
	// Docker is nil when it does not answer. Then the rest is what was last known.
	Docker     *Docker             `json:"docker"`
	Containers []ReportedContainer `json:"containers"`
	Volumes    []ReportedVolume    `json:"volumes"`
	// Memory is nil until it was measured, and when it could not be for a while.
	Memory *MachineMemory `json:"memory"`
	// VolumeNames are those of all volumes of a node in a swarm, without the ones that Docker named itself; empty outside of a swarm.
	VolumeNames []string `json:"volumeNames"`
	// ContainerNetworks are the names and IDs of all networks that any container of a node in a swarm has, running or not, without Docker's built-in ones; empty outside of a swarm.
	ContainerNetworks []string `json:"containerNetworks"`
	// TaskContainers are the containers of Swarm's tasks here.
	TaskContainers []TaskContainer `json:"taskContainers"`
	// Swarm is nil when this node is no manager, or Swarm does not answer: nothing counts as gone then.
	Swarm *ReportedSwarm `json:"swarm"`
	// Directories says that this agent can mount directories of the machine. One from before does not send it, and gets no container with any.
	Directories bool `json:"directories"`
	// Abilities are what this agent can do with containers beyond its first versions. The control service gives it no container that needs another one.
	Abilities []string `json:"abilities,omitempty"`
	// Subnets are always there in what this agent sends, before the first look with nils. One from before does not send them.
	Subnets *ReportedSubnets `json:"subnets,omitempty"`
	// Cleanup is always there in what this agent sends, too.
	Cleanup *ReportedCleanup `json:"cleanup,omitempty"`
	// Mirror is nil until somebody has looked, and from an agent of before.
	Mirror *ReportedMirror `json:"mirror,omitempty"`
	// Health is why this machine takes no new containers now, empty when it does.
	Health []HealthProblem `json:"health,omitempty"`
	// Managed is nil until somebody has looked, and from an agent of before nodes-20.
	Managed *ReportedManaged `json:"managed,omitempty"`
	// BackupStore is nil when this node does not run the managed backup store.
	BackupStore *ReportedBackupStore `json:"backupStore,omitempty"`
}

// HealthProblem is a check that fails.
type HealthProblem struct {
	Check   string `json:"check"`
	Problem string `json:"problem"`
}

// The checks of the agent.
const (
	HealthDisk  = "disk"  // room for Docker's files
	HealthStart = "start" // Docker makes and starts containers
)

// ContainerAbilities are those of this agent. Abilities are those for services.
func ContainerAbilities() []string {
	return []string{"tmpfs", "swap", "process-sandbox", "keep-on-pull-failure", "terminal", "cleanup-run", "managed-directories"}
}

// MachineMemory is what is in use on the machine and what the containers of the wanted list use of it, both at one moment and without the files that Linux
// only keeps in memory.
type MachineMemory struct {
	UsedBytes int64 `json:"usedBytes"`
	OwnBytes  int64 `json:"ownBytes"`
}

// Docker is the engine of the node.
type Docker struct {
	Version      string `json:"version"`
	Swarm        string `json:"swarm"` // none, manager or worker
	KVM          bool   `json:"kvm"`
	Architecture string `json:"architecture"`
	// SwarmNodeID is the id of this node in its swarm, nil outside of one.
	SwarmNodeID *string `json:"swarmNodeId"`
}

// The states of a container that an agent reports.
const (
	StatePulling    = "pulling"
	StateStarting   = "starting"
	StateRunning    = "running"
	StateRestarting = "restarting"
	StateStopping   = "stopping"
	StateStopped    = "stopped"
	StateExited     = "exited"
	StateFailed     = "failed"
	StateGone       = "gone"
)

// ReportedContainer is a container as it is. A nil field is not known, or does not apply.
type ReportedContainer struct {
	ID              string     `json:"id"`
	Generation      int64      `json:"generation"`
	Consumer        string     `json:"consumer"`
	State           string     `json:"state"`
	Health          string     `json:"health"` // none, starting, healthy or unhealthy
	StartedAt       *time.Time `json:"startedAt"`
	FinishedAt      *time.Time `json:"finishedAt"`
	ExitCode        *int       `json:"exitCode"`
	OutOfMemory     bool       `json:"outOfMemory"`
	Image           string     `json:"image"`
	ImageDigest     *string    `json:"imageDigest"`
	MemoryUsedBytes *int64     `json:"memoryUsedBytes"`
	Problem         *string    `json:"problem"`
	PullFailed      bool       `json:"pullFailed,omitempty"`
	Pull            *Pull      `json:"pull"`
	// InspectHash is the SHA-256 of the inspect document that the agent would send now.
	InspectHash *string `json:"inspectHash"`
	// LimitMb is the memory limit that is in force, and LimitChange the WantedContainer.MemoryChange that it belongs to.
	LimitMb     *int64 `json:"limitMb"`
	LimitChange *int64 `json:"limitChange"`
}

// Pull is how far the pull of an image is.
type Pull struct {
	Layers     int   `json:"layers"`
	LayersDone int   `json:"layersDone"`
	Bytes      int64 `json:"bytes"`
	BytesDone  int64 `json:"bytesDone"`
}

// ReportedVolume is a volume with a label of this network.
type ReportedVolume struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	DockerName string `json:"dockerName"`
	Consumer   string `json:"consumer"`
	Shared     bool   `json:"shared"`
	SizeBytes  *int64 `json:"sizeBytes"`
}

// LogAnswer is the page of logs that a LogQuestion asks for.
type LogAnswer struct {
	Lines      []LogLine `json:"lines"`
	NextCursor *string   `json:"nextCursor"`
	// Problem is why there are none, for people.
	Problem *string `json:"problem"`
}

// LogLine is one line of a container's output.
type LogLine struct {
	At     time.Time `json:"at"`
	Stream string    `json:"stream"` // stdout or stderr
	Text   string    `json:"text"`
}

// Containers reads the wanted list, as it came, and its ETag. With the ETag of the last one it waits up to wait for a change;
// the list is nil when there was none.
func (c *Client) Containers(ctx context.Context, etag string, wait time.Duration) (raw []byte, newETag string, err error) {
	header := http.Header{}
	if etag != "" {
		header.Set("If-None-Match", etag)
		header.Set("Prefer", "wait="+strconv.Itoa(int(wait.Seconds())))
	} else {
		wait = 0
	}
	res, raw, err := c.signed(ctx, http.MethodGet, containersPath, nil, header, wait, http.StatusOK, http.StatusNotModified)
	if err != nil {
		return nil, "", err
	}
	if res.StatusCode == http.StatusNotModified {
		if now := res.Header.Get("ETag"); etag == "" || now != "" && now != etag {
			return nil, "", errors.New("the answer is for another question")
		}
		return nil, etag, nil
	}
	return raw, res.Header.Get("ETag"), nil
}

// Inspects are the containers and the services whose inspect document the control service has not in the version of the report.
type Inspects struct{ Containers, Services []string }

// PutContainers is PutContainersReport for who has no services.
func (c *Client) PutContainers(ctx context.Context, r ContainersReport) (inspect []string, err error) {
	both, err := c.PutContainersReport(ctx, r)
	return both.Containers, err
}

// PutContainersReport sends the report. The answer are the containers and services whose inspect document the service has not in the version
// of the report. One whose label is no id of the service has none.
func (c *Client) PutContainersReport(ctx context.Context, r ContainersReport) (Inspects, error) {
	if r.AgentVersion == "" {
		r.AgentVersion = "dev"
	}
	r.Containers, r.Volumes, r.VolumeNames, r.ContainerNetworks, r.TaskContainers, r.Swarm = list(r.Containers), list(r.Volumes), list(r.VolumeNames), list(r.ContainerNetworks), list(r.TaskContainers), r.Swarm.whole()
	body := func(time.Time) ([]byte, error) { return json.Marshal(r) }
	_, raw, err := c.signed(ctx, http.MethodPut, containersPath, body, http.Header{"Content-Type": {"application/json"}}, 0, http.StatusOK)
	if err != nil {
		return Inspects{}, err
	}
	var answer struct {
		Inspect  []string `json:"inspect"`
		Services []string `json:"inspectServices"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return Inspects{}, fmt.Errorf("the answer to the report cannot be read: %w", err)
	}
	// They become part of a path.
	bad := func(id string) bool { return !uuidForm.MatchString(id) }
	return Inspects{slices.DeleteFunc(answer.Inspect, bad), slices.DeleteFunc(answer.Services, bad)}, nil
}

// PutInspect sends the inspect document of a container, without any secret, and its hash as the report has it.
func (c *Client) PutInspect(ctx context.Context, container, hash string, document []byte) error {
	if len(document) > MaxInspect {
		return ErrTooLarge
	}
	header := http.Header{"Content-Type": {"application/json"}, InspectHash: {hash}}
	body := func(time.Time) ([]byte, error) { return document, nil }
	_, _, err := c.signed(ctx, http.MethodPut, containersPath+"/"+url.PathEscape(container)+"/inspect", body, header, 0, http.StatusNoContent)
	return err
}

// PutLogs answers a question about logs. The refusal is a 404 when nobody waits for it any more.
func (c *Client) PutLogs(ctx context.Context, question string, a LogAnswer) error {
	if a.Lines == nil {
		a.Lines = []LogLine{}
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	if len(raw) > MaxLogAnswer {
		return ErrTooLarge
	}
	body := func(time.Time) ([]byte, error) { return raw, nil }
	_, _, err = c.signed(ctx, http.MethodPut, "/nodes/api/agent/container-logs/"+url.PathEscape(question), body, http.Header{"Content-Type": {"application/json"}}, 0, http.StatusNoContent)
	return err
}
