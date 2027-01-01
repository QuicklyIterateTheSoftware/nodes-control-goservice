package nodes

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

func TestContainerMemoryConsumers(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	int32Ptr := func(n int32) *int32 { return &n }
	int64Ptr := func(n int64) *int64 { return &n }

	t.Run("nil when node memory is unmeasured", func(t *testing.T) {
		got := loads(nil).containerMemory(store.ListRoomsRow{ID: "n1"}, nil)
		if got != nil {
			t.Fatalf("got %+v, want nil", got)
		}
	})

	t.Run("empty non-nil slice when no containers take memory", func(t *testing.T) {
		total := int64(10240) * mib
		others := int64(512) * mib
		room := store.ListRoomsRow{ID: "n1", MemoryTotalBytes: &total, MemoryOthersBytes: &others}
		exited := store.ListLoadsRow{
			ID: "c1", NodeID: "n1", Consumer: "qits-release", MemoryMb: 1024, Generation: 1,
			Wanted: "running", State: strPtr("exited"), ReportedGeneration: int64Ptr(1),
			MemoryUsedBytes: int64Ptr(256 * mib),
		}
		got := loads{exited}.containerMemory(room, nil)
		if got == nil {
			t.Fatal("got nil")
		}
		if got.Consumers == nil || len(got.Consumers) != 0 {
			t.Fatalf("consumers = %#v, want non-nil empty slice", got.Consumers)
		}
		if got.LimitsBytes != 0 || got.OthersBytes != others || got.UsableBytes != int64(8192)*mib || got.FreeBytes != int64(7680)*mib {
			t.Fatalf("unexpected totals: %+v", got)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"consumers":[]`) {
			t.Errorf("JSON did not serialize empty consumers as []: %s", raw)
		}
	})

	t.Run("aggregation, reconciliation, usedBytes, allottedBytes, and deterministic sort", func(t *testing.T) {
		total := int64(12288) * mib // 10240 MiB usable (total - 2 GiB)
		others := int64(1000) * mib
		room := store.ListRoomsRow{ID: "n1", MemoryTotalBytes: &total, MemoryOthersBytes: &others}
		percents := map[nodeService]int32{
			{node: "n1", service: "svc-release"}: 40,
			{node: "n1", service: "svc-zero"}:    0,
			{node: "n1", service: "svc-other"}:   25,
			{node: "n2", service: "svc-ws"}:      50, // different node: must not apply to n1
		}
		all := loads{
			// qits-release: 2 taking containers sharing owner "svc-release" (40% allotment)
			// c1 has a held shrinking limit: wanted 512 MiB, reported limitMb 1536 MiB -> counts as 1536 MiB
			{
				ID: "c1", NodeID: "n1", Consumer: "qits-release", MemoryMb: 512, Generation: 1,
				Wanted: "running", State: strPtr("running"), ReportedGeneration: int64Ptr(1),
				MemoryUsedBytes: int64Ptr(600 * mib), LimitMb: int32Ptr(1536), Owner: strPtr("svc-release"),
			},
			// c2 is not reported yet -> takes 1024 MiB, 0 usedBytes
			{
				ID: "c2", NodeID: "n1", Consumer: "qits-release", MemoryMb: 1024, Generation: 1,
				Wanted: "running", Owner: strPtr("svc-release"),
			},
			// c3 is exited on same generation -> excluded from limits, used, and owner check
			{
				ID: "c3", NodeID: "n1", Consumer: "qits-release", MemoryMb: 2048, Generation: 1,
				Wanted: "running", State: strPtr("exited"), ReportedGeneration: int64Ptr(1),
				MemoryUsedBytes: int64Ptr(999 * mib), Owner: nil,
			},
			// beta-tie & alpha-tie: same limitsBytes (1024 MiB) -> alpha-tie must sort before beta-tie
			{
				ID: "c4", NodeID: "n1", Consumer: "beta-tie", MemoryMb: 1024, Generation: 1,
				Wanted: "stopped", State: strPtr("stopped"), ReportedGeneration: int64Ptr(1),
				MemoryUsedBytes: int64Ptr(100 * mib), StartsAgain: true, Owner: strPtr("svc-zero"),
			},
			{
				ID: "c5", NodeID: "n1", Consumer: "alpha-tie", MemoryMb: 1024, Generation: 1,
				Wanted: "running", State: strPtr("running"), ReportedGeneration: int64Ptr(1),
				MemoryUsedBytes: int64Ptr(300 * mib), Owner: strPtr("svc-ws"), // allotted on n2 only -> nil on n1
			},
			// mixed-owners: two different allotted owners -> allottedBytes must be nil
			{
				ID: "c6", NodeID: "n1", Consumer: "mixed-owners", MemoryMb: 256, Generation: 1,
				Wanted: "running", State: strPtr("running"), ReportedGeneration: int64Ptr(1),
				MemoryUsedBytes: int64Ptr(100 * mib), Owner: strPtr("svc-release"),
			},
			{
				ID: "c7", NodeID: "n1", Consumer: "mixed-owners", MemoryMb: 256, Generation: 1,
				Wanted: "running", State: strPtr("stopping"), ReportedGeneration: int64Ptr(1),
				MemoryUsedBytes: int64Ptr(50 * mib), Owner: strPtr("svc-other"),
			},
			// mixed-nil-owner: one allotted owner + one nil owner -> allottedBytes must be nil
			{
				ID: "c8", NodeID: "n1", Consumer: "mixed-nil", MemoryMb: 200, Generation: 1,
				Wanted: "running", State: strPtr("running"), ReportedGeneration: int64Ptr(1),
				MemoryUsedBytes: int64Ptr(80 * mib), Owner: strPtr("svc-release"),
			},
			{
				ID: "c9", NodeID: "n1", Consumer: "mixed-nil", MemoryMb: 100, Generation: 1,
				Wanted: "running", State: strPtr("pulling"), ReportedGeneration: int64Ptr(1),
				MemoryUsedBytes: nil, Owner: nil,
			},
			// container on another node -> must be ignored
			{
				ID: "c10", NodeID: "n2", Consumer: "other-node", MemoryMb: 4096, Generation: 1,
				Wanted: "running", State: strPtr("running"), ReportedGeneration: int64Ptr(1),
				MemoryUsedBytes: int64Ptr(2048 * mib), Owner: strPtr("svc-ws"),
			},
		}

		got := all.containerMemory(room, percents)
		if got == nil {
			t.Fatal("got nil")
		}
		usableBytes := int64(10240) * mib
		releaseAllotted := usableBytes * 40 / 100
		zeroAllotted := int64(0)
		wantConsumers := []apigen.ContainerMemoryConsumer{
			{Consumer: "qits-release", LimitsBytes: 2560 * mib, UsedBytes: 600 * mib, AllottedBytes: &releaseAllotted},
			{Consumer: "alpha-tie", LimitsBytes: 1024 * mib, UsedBytes: 300 * mib, AllottedBytes: nil},
			{Consumer: "beta-tie", LimitsBytes: 1024 * mib, UsedBytes: 0, AllottedBytes: &zeroAllotted},
			{Consumer: "mixed-owners", LimitsBytes: 512 * mib, UsedBytes: 150 * mib, AllottedBytes: nil},
			{Consumer: "mixed-nil", LimitsBytes: 300 * mib, UsedBytes: 80 * mib, AllottedBytes: nil},
		}
		if len(got.Consumers) != len(wantConsumers) {
			t.Fatalf("got %d consumers (%+v), want %d", len(got.Consumers), got.Consumers, len(wantConsumers))
		}
		var sumLimits int64
		for i, want := range wantConsumers {
			c := got.Consumers[i]
			sumLimits += c.LimitsBytes
			if c.Consumer != want.Consumer || c.LimitsBytes != want.LimitsBytes || c.UsedBytes != want.UsedBytes {
				t.Errorf("consumer[%d] = %+v, want %+v", i, c, want)
			}
			if (c.AllottedBytes == nil) != (want.AllottedBytes == nil) ||
				(c.AllottedBytes != nil && *c.AllottedBytes != *want.AllottedBytes) {
				t.Errorf("consumer[%d] (%s) allottedBytes = %v, want %v", i, c.Consumer, c.AllottedBytes, want.AllottedBytes)
			}
		}
		if sumLimits != got.LimitsBytes {
			t.Errorf("sum(consumers[].limitsBytes) = %d != containerMemory.limitsBytes = %d", sumLimits, got.LimitsBytes)
		}
		if got.LimitsBytes+got.OthersBytes+got.FreeBytes != got.UsableBytes {
			t.Errorf("limits(%d) + others(%d) + free(%d) != usable(%d)", got.LimitsBytes, got.OthersBytes, got.FreeBytes, got.UsableBytes)
		}
	})
}
