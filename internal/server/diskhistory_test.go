package server_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestNodeDiskHistory(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "lab")
	e.Join(t, "lab", "lab")

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	e.Clock.Set(t0)
	putResources(t, e, 1, "lab", resources("/", "/boot/efi"))

	e.Clock.Set(t0.Add(2 * time.Hour))
	body := resources("/")
	body["fileSystems"] = []any{
		map[string]any{"mountPoint": "/", "sizeBytes": 1000, "usedBytes": 700, "availableBytes": 300},
	}
	putResources(t, e, 1, "lab", body)

	type point struct {
		At              time.Time `json:"at"`
		LowestFreeBytes int64     `json:"lowestFreeBytes"`
		TotalBytes      int64     `json:"totalBytes"`
	}
	type resp struct {
		NodeID string  `json:"nodeId"`
		Name   string  `json:"name"`
		Points []point `json:"points"`
	}

	// Default 24h returns both points oldest first, resolving by name.
	var got resp
	e.Must(t, "qits:agent", "GET", "/nodes/api/nodes/lab/disk-history", nil, &got)
	if got.NodeID != testkit.ID(1) || got.Name != "lab" || len(got.Points) != 2 {
		t.Fatalf("default 24h: %+v", got)
	}
	if !got.Points[0].At.Equal(t0) || got.Points[0].LowestFreeBytes != 600 || got.Points[0].TotalBytes != 1000 {
		t.Errorf("point[0] = %+v", got.Points[0])
	}
	if !got.Points[1].At.Equal(t0.Add(2*time.Hour)) || got.Points[1].LowestFreeBytes != 300 || got.Points[1].TotalBytes != 1000 {
		t.Errorf("point[1] = %+v", got.Points[1])
	}

	// Resolving by UUID and filtering to 1 hour.
	var recent resp
	e.Must(t, "qits:agent", "GET", "/nodes/api/nodes/"+testkit.ID(1)+"/disk-history?hours=1", nil, &recent)
	if len(recent.Points) != 1 || recent.Points[0].LowestFreeBytes != 300 {
		t.Errorf("hours=1: %+v", recent)
	}

	// Invalid hours -> 400 invalid-request.
	for _, bad := range []string{"0", "241", "-1", "a-day"} {
		e.Refused(t, 400, "invalid-request", "qits:agent", "GET", "/nodes/api/nodes/lab/disk-history?hours="+bad, nil)
	}

	// Unknown node -> 404 unknown-node.
	e.Refused(t, 404, "unknown-node", "qits:agent", "GET", "/nodes/api/nodes/nowhere/disk-history", nil)
}
