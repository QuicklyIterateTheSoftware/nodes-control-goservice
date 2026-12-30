package nodes_test

import (
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestDiskHistoryRecordRewritePruneAndFallback(t *testing.T) {
	const gib = int64(1) << 30
	e := testkit.Start(t)
	e.Sync(t, "box")
	e.Join(t, "box", "box")

	put := func(usedGiB int64) {
		t.Helper()
		a, err := e.Nodes.Authenticate(t.Context(), testkit.Sign(t, "box", e.Claims(testkit.ID(1))), func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		err = e.Nodes.PutResources(t.Context(), a, apigen.AgentResources{
			Memory: apigen.MemoryUsage{TotalBytes: 8 * gib, UsedBytes: 2 * gib, AvailableBytes: 6 * gib},
			Cpu:    apigen.CpuUsage{Cores: 4},
			FileSystems: []apigen.FileSystemUsage{
				{MountPoint: "/boot/efi", SizeBytes: 500 << 20, UsedBytes: 499 << 20, AvailableBytes: 1 << 20},
				{MountPoint: "/", SizeBytes: 100 * gib, UsedBytes: usedGiB * gib, AvailableBytes: (100 - usedGiB) * gib},
			},
			UnmeasurableMountPoints: []string{},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	t0 := time.Date(2026, 6, 1, 10, 0, 10, 0, time.UTC)
	e.Clock.Set(t0)
	put(20) // 80 GiB free in [10:00, 10:05)

	// Higher free (lower used) in the same interval does not raise the low-water mark.
	e.Clock.Set(t0.Add(time.Minute))
	put(10) // 90 GiB free

	// Drop by < 1 GiB (500 MiB) stays buffered in the running interval, then flushes when next interval starts.
	e.Clock.Set(t0.Add(2 * time.Minute))
	a, err := e.Nodes.Authenticate(t.Context(), testkit.Sign(t, "box", e.Claims(testkit.ID(1))), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Nodes.PutResources(t.Context(), a, apigen.AgentResources{
		Memory: apigen.MemoryUsage{TotalBytes: 8 * gib, UsedBytes: 2 * gib, AvailableBytes: 6 * gib},
		Cpu:    apigen.CpuUsage{Cores: 4},
		FileSystems: []apigen.FileSystemUsage{
			{MountPoint: "/", SizeBytes: 100 * gib, UsedBytes: 20*gib + (500 << 20), AvailableBytes: 79 * gib},
		},
		UnmeasurableMountPoints: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	// Before interval closes, DB still has 80 GiB.
	h, err := e.Nodes.DiskHistory(t.Context(), "box", 1)
	if err != nil || len(h.Points) != 1 || h.Points[0].LowestFreeBytes != 80*gib {
		t.Fatalf("mid-interval: %+v %v", h, err)
	}

	// Next interval [10:05, 10:10) flushes the final low of [10:00, 10:05) and records [10:05, 10:10).
	e.Clock.Set(t0.Add(5 * time.Minute))
	put(25) // 75 GiB free

	// Drop by >= 1 GiB within [10:05, 10:10) writes immediately.
	e.Clock.Set(t0.Add(6 * time.Minute))
	put(27) // 73 GiB free

	h, err = e.Nodes.DiskHistory(t.Context(), testkit.ID(1), 24)
	if err != nil {
		t.Fatal(err)
	}
	if h.NodeID != testkit.ID(1) || h.Name != "box" || len(h.Points) != 2 {
		t.Fatalf("history = %+v", h)
	}
	wantFirst := 80*gib - (500 << 20)
	if !h.Points[0].At.Equal(time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)) || h.Points[0].LowestFreeBytes != wantFirst || h.Points[0].TotalBytes != 100*gib {
		t.Errorf("point[0] = %+v, want free=%d", h.Points[0], wantFirst)
	}
	if !h.Points[1].At.Equal(time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)) || h.Points[1].LowestFreeBytes != 73*gib {
		t.Errorf("point[1] = %+v, want free=%d", h.Points[1], 73*gib)
	}

	// Bounds & unknown node.
	for _, bad := range []int{0, -1, 241} {
		var ref *nodes.Refusal
		if _, err := e.Nodes.DiskHistory(t.Context(), "box", bad); !errors.As(err, &ref) || ref.Code != "invalid-request" {
			t.Errorf("hours=%d: err=%v, want invalid-request", bad, err)
		}
	}
	if _, err := e.Nodes.DiskHistory(t.Context(), "missing", 24); !errors.Is(err, nodes.ErrUnknownNode) {
		t.Errorf("missing node: err=%v, want ErrUnknownNode", err)
	}

	// Pruning deletes rows older than 10 days and keeps newer ones.
	e.Clock.Set(t0.Add(nodes.DiskHistoryKeep + time.Minute)) // 10:00 is past 10d, 10:05 is within 10d
	if err := e.Nodes.PruneDiskHistory(t.Context()); err != nil {
		t.Fatal(err)
	}
	h, err = e.Nodes.DiskHistory(t.Context(), "box", 240)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Points) != 1 || !h.Points[0].At.Equal(time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)) {
		t.Errorf("after prune: %+v", h.Points)
	}

	// DB-failure buffering: while Pool is closed, PutResources fails on DB write but buffers the
	// disk history interval; once Pool is restored, the next PutResources flushes both intervals.
	t1 := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	e.Clock.Set(t1)
	agentFail, err := e.Nodes.Authenticate(t.Context(), testkit.Sign(t, "box", e.Claims(testkit.ID(1))), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	livePool := e.Nodes.Pool
	closedPool := testkit.OpenDB(t)
	closedPool.Close()
	e.Nodes.Pool = closedPool
	if err := e.Nodes.PutResources(t.Context(), agentFail, apigen.AgentResources{
		Memory: apigen.MemoryUsage{TotalBytes: 8 * gib, UsedBytes: 2 * gib, AvailableBytes: 6 * gib},
		Cpu:    apigen.CpuUsage{Cores: 4},
		FileSystems: []apigen.FileSystemUsage{
			{MountPoint: "/", SizeBytes: 100 * gib, UsedBytes: 95 * gib, AvailableBytes: 5 * gib},
		},
		UnmeasurableMountPoints: []string{},
	}); err == nil {
		t.Fatal("expected error with closed pool")
	}
	// Restore pool and report in the next 5-minute interval.
	e.Nodes.Pool = livePool
	e.Clock.Set(t1.Add(5 * time.Minute))
	put(90) // 10 GiB free in [12:05, 12:10)

	h, err = e.Nodes.DiskHistory(t.Context(), "box", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Points) != 2 {
		t.Fatalf("after recovery: got %d points (%+v), want 2", len(h.Points), h.Points)
	}
	if !h.Points[0].At.Equal(t1) || h.Points[0].LowestFreeBytes != 5*gib {
		t.Errorf("buffered point[0] = %+v, want at=%v free=%d", h.Points[0], t1, 5*gib)
	}
	if !h.Points[1].At.Equal(t1.Add(5*time.Minute)) || h.Points[1].LowestFreeBytes != 10*gib {
		t.Errorf("recovered point[1] = %+v, want free=%d", h.Points[1], 10*gib)
	}
}
