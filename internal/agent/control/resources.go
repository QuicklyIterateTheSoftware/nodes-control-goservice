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
	Load        *Load        `json:"load"`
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

// Load is how much the machine has to do (nodes-71). What could not be measured is nil, and never 0.
type Load struct {
	// Seconds are over how long Busy and Waiting are averaged: about 30, less right after the start, nil before that.
	Seconds *int         `json:"seconds"`
	Average *AverageLoad `json:"average"`
	Busy    *BusyLoad    `json:"busy"`
	Waiting *WaitingLoad `json:"waiting"`
}

// Scope says whose figure one is.
type Scope string

// The scopes: a machine that is no container; the container that the agent runs in; the host of that container, with
// everything else that runs there; and not known.
const (
	OfMachine   Scope = "machine"
	OfContainer Scope = "container"
	OfHost      Scope = "host"
	OfUnknown   Scope = "unknown"
)

// AverageLoad is Linux's load average of the last minute: what runs, waits for a processor, or waits for a disk.
type AverageLoad struct {
	OneMinute float64 `json:"oneMinute"`
	CPUs      *int    `json:"cpus"` // that it is spread over
	Of        Scope   `json:"of"`
}

// BusyLoad is how busy the processors were. Waiting for a disk is not busy.
type BusyLoad struct {
	Percent float64 `json:"percent"`
	CPUs    int     `json:"cpus"`
	Of      Scope   `json:"of"`
}

// WaitingLoad is the share of the time in which work waited (the kernel's pressure stall information).
type WaitingLoad struct {
	CPUPercent   *float64 `json:"cpuPercent"`   // some of it for a processor
	IOPercent    *float64 `json:"ioPercent"`    // some of it for a disk
	AllIOPercent *float64 `json:"allIoPercent"` // all of it at once for a disk, so that nothing went on
	Of           Scope    `json:"of"`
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
