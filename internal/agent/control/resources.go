package control

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Resources are what the agent measured of its machine (section 4.6 of the contract): the newest values only.
type Resources struct {
	Memory      Memory       `json:"memory"`
	CPU         CPU          `json:"cpu"`
	FileSystems []FileSystem `json:"fileSystems"`
	// UnmeasurableMountPoints are file systems that another mount covers where the agent runs.
	UnmeasurableMountPoints []string `json:"unmeasurableMountPoints"`
}

// Memory is from /proc/meminfo.
type Memory struct {
	TotalBytes     int64 `json:"totalBytes"`
	AvailableBytes int64 `json:"availableBytes"`
	UsedBytes      int64 `json:"usedBytes"`
}

// CPU are the processors, and how busy they were between the last two samples: nil until there are two.
type CPU struct {
	Cores       int      `json:"cores"`
	BusyPercent *float64 `json:"busyPercent"`
}

// FileSystem is one, as df counts it.
type FileSystem struct {
	MountPoint     string `json:"mountPoint"`
	SizeBytes      int64  `json:"sizeBytes"`
	UsedBytes      int64  `json:"usedBytes"`
	AvailableBytes int64  `json:"availableBytes"`
}

// Resources sends what the agent measured. A list that is nil goes as an empty one.
func (c *Client) Resources(ctx context.Context, r Resources) error {
	if r.FileSystems == nil {
		r.FileSystems = []FileSystem{}
	}
	if r.UnmeasurableMountPoints == nil {
		r.UnmeasurableMountPoints = []string{}
	}
	body := func(time.Time) ([]byte, error) { return json.Marshal(r) }
	_, _, err := c.signed(ctx, http.MethodPut, "/nodes/api/agent/resources", body, http.Header{"Content-Type": {"application/json"}}, 0, http.StatusNoContent)
	return err
}
