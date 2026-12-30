package nodes

import (
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

func i64(v int64) *int64 { return &v }

func TestAppendUsagePointsThinning(t *testing.T) {
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var points []apigen.ContainerUsagePoint
	every := baseUsageEverySeconds

	// Feed 250 samples at 5 s spacing; put distinct peaks in the middle and verify they survive thinning.
	const total = 250
	for i := range total {
		mem := int64(100 + i)
		nodeMem := int64(1000 + i)
		if i == 101 {
			mem = 999999 // peak container memory on an odd index
		}
		if i == 42 {
			nodeMem = 8888888 // peak node memory on an even index
		}
		p := apigen.ContainerUsagePoint{
			At:              base.Add(time.Duration(i*5) * time.Second),
			CpuMs:           i64(int64(i * 10)),
			MemoryBytes:     i64(mem),
			NodeCpuMs:       i64(int64(i * 20)),
			NodeMemoryBytes: i64(nodeMem),
		}
		points, every = appendUsagePoints(points, every, []apigen.ContainerUsagePoint{p})
	}

	if len(points) > maxUsageSeriesPoints {
		t.Fatalf("len(points) = %d, exceeds %d", len(points), maxUsageSeriesPoints)
	}
	if every != 10 {
		t.Fatalf("every = %d, want 10", every)
	}
	// Newest sample must be preserved at the end with its exact timestamp and running totals.
	last := points[len(points)-1]
	wantLastAt := base.Add(time.Duration((total-1)*5) * time.Second)
	if !last.At.Equal(wantLastAt) {
		t.Errorf("last.At = %v, want %v", last.At, wantLastAt)
	}
	if last.CpuMs == nil || *last.CpuMs != int64((total-1)*10) {
		t.Errorf("last.CpuMs = %v, want %d", last.CpuMs, (total-1)*10)
	}

	// Peak container memory and peak node memory must be preserved.
	var maxMem, maxNodeMem int64
	for _, p := range points {
		if p.MemoryBytes != nil && *p.MemoryBytes > maxMem {
			maxMem = *p.MemoryBytes
		}
		if p.NodeMemoryBytes != nil && *p.NodeMemoryBytes > maxNodeMem {
			maxNodeMem = *p.NodeMemoryBytes
		}
	}
	if maxMem != 999999 {
		t.Errorf("max container memory = %d, want 999999", maxMem)
	}
	if maxNodeMem != 8888888 {
		t.Errorf("max node memory = %d, want 8888888", maxNodeMem)
	}

	// Re-sending an already-stored timestamp is idempotent.
	before := len(points)
	points, every = appendUsagePoints(points, every, []apigen.ContainerUsagePoint{last})
	if len(points) != before || every != 10 {
		t.Errorf("duplicate timestamp changed series: len=%d (was %d), every=%d", len(points), before, every)
	}

	// Folding a spike into an already-thinned series (every=10) preserves the spike when the next 5 s sample arrives.
	t1 := wantLastAt.Add(5 * time.Second)
	t2 := wantLastAt.Add(10 * time.Second)
	points, every = appendUsagePoints(points, every, []apigen.ContainerUsagePoint{
		{At: t1, CpuMs: i64(5000), MemoryBytes: i64(7777777), NodeMemoryBytes: i64(9999999)},
		{At: t2, CpuMs: i64(5050), MemoryBytes: i64(200), NodeMemoryBytes: i64(300)},
	})
	tail := points[len(points)-1]
	if !tail.At.Equal(t2) || *tail.CpuMs != 5050 {
		t.Errorf("tail = %+v, want at=%v cpuMs=5050", tail, t2)
	}
	if *tail.MemoryBytes != 7777777 || *tail.NodeMemoryBytes != 9999999 {
		t.Errorf("folded peak lost: mem=%v nodeMem=%v", tail.MemoryBytes, tail.NodeMemoryBytes)
	}
}
