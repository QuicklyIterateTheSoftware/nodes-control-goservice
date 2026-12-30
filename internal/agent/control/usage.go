package control

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"
)

const usagePath = "/nodes/api/agent/container-usage"

// ContainersUsage is what containers of this machine use, all of them and not only those of the control service: the newest reading of each, and one last
// time a container that has ended (nodes-146). It has amounts only, and no name of a file or a program.
//
// Everything that is a total only grows while a container runs, so a report that is lost costs detail and no amount. A nil figure is not known, never 0.
type ContainersUsage struct {
	// Node is what the whole machine used at the moment of the readings.
	Node       *MachineUsage    `json:"node"`
	Containers []ContainerUsage `json:"containers"`
	// Series holds buffered 5 s samples of managed containers (with qits.nodes.id) and their node (qits-5973).
	Series []ContainerUsageSeries `json:"series,omitempty"`
	// Live is a report in between, for those who look at it now (nodes-153).
	Live bool `json:"live,omitempty"`
}

// MachineUsage are the totals of the machine since it started, and its memory now.
type MachineUsage struct {
	At           time.Time `json:"at"`
	Cores        *int      `json:"cores"`
	CPUMs        *int64    `json:"cpuMs"`
	MemoryBytes  *int64    `json:"memoryBytes"`
	UsedBytes    *int64    `json:"usedBytes"`
	ReadBytes    *int64    `json:"readBytes"`
	WriteBytes   *int64    `json:"writeBytes"`
	WaitCPUMs    *int64    `json:"waitCpuMs,omitempty"`
	WaitDiskMs   *int64    `json:"waitDiskMs,omitempty"`
	WaitMemoryMs *int64    `json:"waitMemoryMs,omitempty"`
}

// ContainerUsage is one container. The names that say whose it is are labels of Docker, as they came.
type ContainerUsage struct {
	ID   string `json:"id"` // Docker's
	Name string `json:"name"`
	// Container is the id at the control service, of those that it gave to this node.
	Container *string `json:"container"`
	Consumer  *string `json:"consumer"`
	// Application is the deployment (qits.platform.deployments.app-name), and Service the service of a swarm.
	Application *string `json:"application"`
	Service     *string `json:"service"`
	// Part is what of the node itself it is: mirror, relay or terminal.
	Part        *string `json:"part"`
	Version     *string `json:"version"`
	Environment *string `json:"environment"`
	Instance    *string `json:"instance"`

	StartedAt time.Time `json:"startedAt"`
	// At is when the figures were read.
	At time.Time `json:"at"`
	// EndedAt is nil while it runs. With it this is the closing record: the last reading before the end.
	EndedAt  *time.Time `json:"endedAt"`
	ExitCode *int       `json:"exitCode"`

	Memory       MemoryUse `json:"memory"`
	CPUMs        *int64    `json:"cpuMs"`
	Disk         *DiskUse  `json:"disk"` // nil where the kernel does not count it for a container, as on ZFS
	WaitCPUMs    *int64    `json:"waitCpuMs,omitempty"`
	WaitDiskMs   *int64    `json:"waitDiskMs,omitempty"`
	WaitMemoryMs *int64    `json:"waitMemoryMs,omitempty"`
}

// ContainerUsageSeries is a batch of 5 s samples for one managed container and its node.
type ContainerUsageSeries struct {
	Container       string                `json:"container"`
	Consumer        *string               `json:"consumer,omitempty"`
	StartedAt       time.Time             `json:"startedAt"`
	EndedAt         *time.Time            `json:"endedAt,omitempty"`
	Cores           *int                  `json:"cores,omitempty"`
	NodeMemoryBytes *int64                `json:"nodeMemoryBytes,omitempty"`
	DiskMeasured    bool                  `json:"diskMeasured"`
	Points          []ContainerUsagePoint `json:"points"`
}

// ContainerUsagePoint is one 5 s reading of a managed container and its node at the same timestamp.
type ContainerUsagePoint struct {
	At               time.Time `json:"at"`
	CPUMs            *int64    `json:"cpuMs"`
	MemoryBytes      *int64    `json:"memoryBytes"`
	ReadBytes        *int64    `json:"readBytes"`
	WriteBytes       *int64    `json:"writeBytes"`
	WaitCPUMs        *int64    `json:"waitCpuMs"`
	WaitDiskMs       *int64    `json:"waitDiskMs"`
	WaitMemoryMs     *int64    `json:"waitMemoryMs"`
	NodeCPUMs        *int64    `json:"nodeCpuMs"`
	NodeMemoryBytes  *int64    `json:"nodeMemoryBytes"`
	NodeReadBytes    *int64    `json:"nodeReadBytes"`
	NodeWriteBytes   *int64    `json:"nodeWriteBytes"`
	NodeWaitCPUMs    *int64    `json:"nodeWaitCpuMs"`
	NodeWaitDiskMs   *int64    `json:"nodeWaitDiskMs"`
	NodeWaitMemoryMs *int64    `json:"nodeWaitMemoryMs"`
}

// MemoryUse is the memory of a container's cgroup.
type MemoryUse struct {
	CurrentBytes *int64 `json:"currentBytes"` // with the files that Linux only keeps
	AnonBytes    *int64 `json:"anonBytes"`    // what a limit is judged by
	FileBytes    *int64 `json:"fileBytes"`
	// InUseBytes is current less the files that the kernel can take back (active_file and inactive_file).
	InUseBytes *int64 `json:"inUseBytes"`
	// HighestAnonBytes and HighestInUseBytes are the highest readings since the last report that arrived.
	HighestAnonBytes  *int64 `json:"highestAnonBytes"`
	HighestInUseBytes *int64 `json:"highestInUseBytes"`
	PeakBytes         *int64 `json:"peakBytes"`  // memory.peak: the kernel's own, with files, since the start
	LimitBytes        *int64 `json:"limitBytes"` // nil also without a limit
	// The counters go on over a restart of the same container.
	Kills     int64 `json:"kills"`
	LimitHits int64 `json:"limitHits"`
	OutEvents int64 `json:"outOfMemoryEvents"`
}

// DiskUse are the bytes that a container read from and wrote to disks.
type DiskUse struct {
	ReadBytes  int64 `json:"readBytes"`
	WriteBytes int64 `json:"writeBytes"`
}

// PutContainersUsage sends a report, with its times by the service's clock. A control service from before nodes-146 refuses it.
func (c *Client) PutContainersUsage(ctx context.Context, u ContainersUsage) error {
	u.Containers = list(u.Containers)
	body := func(time.Time) ([]byte, error) { return json.Marshal(u.shifted(c.Skew())) }
	_, _, err := c.signed(ctx, http.MethodPut, usagePath, body, http.Header{"Content-Type": {"application/json"}}, 0, http.StatusNoContent)
	return err
}

// shifted is the report with skew added to each time that is of this machine's clock.
func (u ContainersUsage) shifted(skew time.Duration) ContainersUsage {
	if skew == 0 {
		return u
	}
	if u.Node != nil {
		node := *u.Node
		node.At = node.At.Add(skew)
		u.Node = &node
	}
	u.Containers = slices.Clone(u.Containers)
	for i := range u.Containers {
		c := &u.Containers[i]
		c.At, c.StartedAt = c.At.Add(skew), c.StartedAt.Add(skew)
		if c.EndedAt != nil {
			ended := c.EndedAt.Add(skew)
			c.EndedAt = &ended
		}
	}
	if len(u.Series) > 0 {
		u.Series = slices.Clone(u.Series)
		for i := range u.Series {
			s := &u.Series[i]
			s.StartedAt = s.StartedAt.Add(skew)
			if s.EndedAt != nil {
				ended := s.EndedAt.Add(skew)
				s.EndedAt = &ended
			}
			s.Points = slices.Clone(s.Points)
			for j := range s.Points {
				s.Points[j].At = s.Points[j].At.Add(skew)
			}
		}
	}
	return u
}
