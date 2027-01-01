package nodes

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// machineKeeps is what a node without a setting keeps for itself.
	machineKeeps = 2 << 30
	// maxUsableMemory is 16 TiB, in MiB.
	maxUsableMemory = 16 << 20
)

// usable is how much memory of a machine containers may use. A setting above what was measured has no effect.
func usable(total int64, settingMb *int32) int64 {
	if settingMb != nil && int64(*settingMb)*mib <= total {
		return int64(*settingMb) * mib
	}
	return max(total-machineKeeps, 0)
}

// counted is the memory that a container takes on its node: its limit, whatever it uses. The larger one that its node still has counts
// (heldlimit.go).
func counted(c store.ListLoadsRow) int64 { return int64(max(c.MemoryMb, heldMb(c))) * mib }

// limits is what the containers of a node take together, without one of them.
func (l loads) limits(node, without string) (sum int64) {
	for _, c := range l {
		if c.NodeID == node && c.ID != without && takes(c) {
			sum += counted(c)
		}
	}
	return sum
}

// others is what everything but the containers counted in limits uses on a machine whose memory was measured. An agent from before
// nodes-64 does not measure it: then it is what is in use there less what its containers used last, which is not of the same moment.
func (l loads) others(room store.ListRoomsRow) int64 {
	if room.MemoryOthersBytes != nil {
		return *room.MemoryOthersBytes
	}
	used := *room.MemoryUsedBytes
	for _, c := range l {
		if c.NodeID == room.ID && c.State != nil && busy(*c.State) && c.MemoryUsedBytes != nil {
			used -= *c.MemoryUsedBytes
		}
	}
	return max(used, 0)
}

// free is the memory of a node that a container can get, without what one of them has already. It is below zero when more was given
// away than there is now.
func (l loads) free(room store.ListRoomsRow, without string) int64 {
	return usable(*room.MemoryTotalBytes, room.UsableMemoryMb) - l.limits(room.ID, without) - l.others(room)
}

// setBelow says for people that the setting of a node is why it has less than wanted bytes free, "" when it is not.
func setBelow(room store.ListRoomsRow, free, wanted int64) string {
	total := *room.MemoryTotalBytes
	now, without := usable(total, room.UsableMemoryMb), usable(total, nil)
	if room.UsableMemoryMb == nil || free >= wanted || free+without-now < wanted {
		return ""
	}
	return fmt.Sprintf(". The setting for the usable memory of the node %s is the reason: %d MiB of the %d MiB that it has", room.TargetName, now/mib, total/mib)
}

// containerMemory is how the memory of a node is given to containers, nil while nothing was measured there.
func (l loads) containerMemory(room store.ListRoomsRow, percents map[nodeService]int32) *apigen.MemoryForContainers {
	if room.MemoryTotalBytes == nil {
		return nil
	}
	usableBytes := usable(*room.MemoryTotalBytes, room.UsableMemoryMb)
	type consumerAccum struct {
		limitsBytes int64
		usedBytes   int64
		owner       string
		ownerSet    bool
		ownerMixed  bool
	}
	byConsumer := map[string]*consumerAccum{}
	for _, c := range l {
		if c.NodeID != room.ID || !takes(c) {
			continue
		}
		acc := byConsumer[c.Consumer]
		if acc == nil {
			acc = &consumerAccum{}
			byConsumer[c.Consumer] = acc
		}
		acc.limitsBytes += counted(c)
		if c.State != nil && busy(*c.State) && c.MemoryUsedBytes != nil {
			acc.usedBytes += *c.MemoryUsedBytes
		}
		if c.Owner == nil || *c.Owner == "" {
			acc.ownerMixed = true
		} else if !acc.ownerSet {
			acc.owner = *c.Owner
			acc.ownerSet = true
		} else if acc.owner != *c.Owner {
			acc.ownerMixed = true
		}
	}
	consumers := make([]apigen.ContainerMemoryConsumer, 0, len(byConsumer))
	for consumer, acc := range byConsumer {
		var allottedBytes *int64
		if !acc.ownerMixed && acc.ownerSet {
			if percent, ok := percents[nodeService{room.ID, acc.owner}]; ok {
				b := usableBytes * int64(percent) / 100
				allottedBytes = &b
			}
		}
		consumers = append(consumers, apigen.ContainerMemoryConsumer{
			Consumer:      consumer,
			LimitsBytes:   acc.limitsBytes,
			UsedBytes:     acc.usedBytes,
			AllottedBytes: allottedBytes,
		})
	}
	slices.SortFunc(consumers, func(a, b apigen.ContainerMemoryConsumer) int {
		if c := cmp.Compare(b.LimitsBytes, a.LimitsBytes); c != 0 {
			return c
		}
		return cmp.Compare(a.Consumer, b.Consumer)
	})
	return &apigen.MemoryForContainers{
		UsableBytes: usableBytes,
		LimitsBytes: l.limits(room.ID, ""),
		OthersBytes: l.others(room),
		FreeBytes:   max(l.free(room, ""), 0),
		Consumers:   consumers,
	}
}

// PutUsableMemory says how much memory of a node containers may use, nil for what was measured less what the machine keeps.
// Nothing that runs is stopped by it.
func (n *Nodes) PutUsableMemory(ctx context.Context, target string, mb *int32, by string) (apigen.Node, error) {
	if mb != nil && (*mb < 1 || *mb > maxUsableMemory) {
		return apigen.Node{}, Invalid("usableMemoryMb is %d, not 1 to %d", *mb, maxUsableMemory)
	}
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		if same(node.UsableMemoryMb, mb) {
			return nil
		}
		n.Log.InfoContext(ctx, "the usable memory of a node is set", "node", node.ID, "target", node.TargetName, "mb", mb, "before", node.UsableMemoryMb, "by", by)
		if err := t.SetUsableMemory(ctx, store.SetUsableMemoryParams{ID: node.ID, UsableMemoryMb: mb}); err != nil {
			return err
		}
		return t.tell(ctx, changeSettings, node.ID)
	})
}
