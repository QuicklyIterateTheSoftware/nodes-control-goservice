package nodes

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// A memory limit goes down only once that kills nothing (nodes-69), so the node can have a larger one than the wanted one for a while.
// The larger one counts until its agent says that the lower one is in force.
//
// While nobody knows which limit is there, limit_mb of the report is the largest that it can be, and limit_change is 0, the number of no
// change. That is so after a restart of the agent, and when a limit is lowered that had not come into force yet.

// heldMb is the limit that a container may still have on its node, 0 when nothing is known of one.
func heldMb(c store.ListLoadsRow) int32 {
	if c.LimitMb == nil || c.State == nil || !busy(*c.State) {
		return 0
	}
	return *c.LimitMb
}

func isHeld(r store.ReportedContainer) bool { return r.LimitChange != nil && *r.LimitChange == 0 }

// holdLimit goes before a change of the memory of c.
func (w *work) holdLimit(ctx context.Context, c store.Container, memoryMb int32) error {
	if memoryMb >= c.MemoryMb {
		return nil
	}
	return w.HoldLimit(ctx, store.HoldLimitParams{NodeID: c.NodeID, ID: c.ID, Before: c.MemoryMb, Change: c.MemoryChange})
}

// numbersOfHeld are the numbers of the last changes of memory on a node, by container; nil when no limit is held there.
func (w *work) numbersOfHeld(ctx context.Context, node string, rows []store.ReportedContainer) (map[string]int64, error) {
	held := false
	for _, r := range rows {
		held = held || isHeld(r)
	}
	if !held {
		return nil, nil
	}
	all, err := w.ListContainersOf(ctx, node)
	numbers := map[string]int64{}
	for _, c := range all {
		numbers[c.ID] = c.MemoryChange
	}
	return numbers, err
}

// keepLimit keeps the largest limit that a container can have, when its agent does not say now which one that is, or says one of before
// the change with the number last. was is what was known before the report row.
func keepLimit(was store.ReportedContainer, row *store.ReportedContainer, last int64) {
	switch {
	case was.LimitMb == nil || !busy(row.State):
		return
	case row.LimitMb == nil:
	case isHeld(was) && *row.LimitMb < *was.LimitMb && (row.LimitChange == nil || *row.LimitChange < last):
	default:
		return
	}
	none := int64(0)
	row.LimitMb, row.LimitChange = was.LimitMb, &none
}

// memoryWaits is why a container still has a larger limit than the wanted one, nil when it has not or when its agent has not said why.
func memoryWaits(c store.Container, r store.ReportedContainer) *apigen.MemoryWaits {
	if r.LimitMb == nil || *r.LimitMb <= c.MemoryMb || r.Problem == nil || c.Wanted != apigen.ContainerWantedRunning.String() {
		return nil
	}
	return &apigen.MemoryWaits{CountedMb: *r.LimitMb, Reason: *r.Problem}
}
