package nodes

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	maxFileSystems = 64
	maxMountPoint  = 4096 // bytes, PATH_MAX of Linux
	// resourcesFresh is how old the values of a node may be and still count as current. The agents send them every 15 s.
	resourcesFresh = time.Minute
	maxLoadSeconds = 3600
)

// validResources checks what an agent measured.
func validResources(r apigen.AgentResources) error {
	m, c := r.Memory, r.Cpu
	switch {
	case m.TotalBytes < 0 || m.AvailableBytes < 0 || m.UsedBytes < 0:
		return Invalid("memory has a negative number")
	case c.Cores < 1:
		return Invalid("cpu.cores is %d; a machine has at least 1", c.Cores)
	case c.BusyPercent != nil && (*c.BusyPercent < 0 || *c.BusyPercent > 100):
		return Invalid("cpu.busyPercent is %g, not 0 to 100; null until there are two samples", *c.BusyPercent)
	case r.FileSystems == nil || r.UnmeasurableMountPoints == nil:
		return Invalid("fileSystems or unmeasurableMountPoints is missing; [] is none")
	case len(r.FileSystems) > maxFileSystems:
		return Invalid("%d file systems, more than %d", len(r.FileSystems), maxFileSystems)
	case len(r.UnmeasurableMountPoints) > maxFileSystems:
		return Invalid("%d unmeasurable mount points, more than %d", len(r.UnmeasurableMountPoints), maxFileSystems)
	}
	if err := validLoad(r.Load); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, f := range r.FileSystems {
		if err := mountPoint(f.MountPoint, seen); err != nil {
			return err
		}
		if f.SizeBytes < 0 || f.UsedBytes < 0 || f.AvailableBytes < 0 {
			return Invalid("the file system at %.80q has a negative number", f.MountPoint)
		}
	}
	seen = map[string]bool{}
	for _, p := range r.UnmeasurableMountPoints {
		if err := mountPoint(p, seen); err != nil {
			return err
		}
	}
	return nil
}

// validLoad checks how loaded an agent says its machine is.
func validLoad(l *apigen.MachineLoad) error {
	if l == nil {
		return nil
	}
	percent := func(name string, p *float64) error {
		if p != nil && (*p < 0 || *p > 100) {
			return Invalid("load.%s is %g, not 0 to 100", name, *p)
		}
		return nil
	}
	if l.Seconds != nil && (*l.Seconds < 1 || *l.Seconds > maxLoadSeconds) {
		return Invalid("load.seconds is %d, not 1 to %d; null when nothing is averaged yet", *l.Seconds, maxLoadSeconds)
	}
	if a := l.Average; a != nil {
		switch {
		case a.OneMinute < 0:
			return Invalid("load.average.oneMinute is %g, below 0", a.OneMinute)
		case a.Cpus != nil && *a.Cpus < 1:
			return Invalid("load.average.cpus is %d; a machine has at least 1", *a.Cpus)
		case a.Of.IsZero():
			return Invalid("load.average.of is missing")
		}
	}
	if b := l.Busy; b != nil {
		switch {
		case b.Cpus < 1:
			return Invalid("load.busy.cpus is %d; a machine has at least 1", b.Cpus)
		case b.Of.IsZero():
			return Invalid("load.busy.of is missing")
		}
		if err := percent("busy.percent", &b.Percent); err != nil {
			return err
		}
	}
	if w := l.Waiting; w != nil {
		if w.Of.IsZero() {
			return Invalid("load.waiting.of is missing")
		}
		for name, p := range map[string]*float64{"cpuPercent": w.CpuPercent, "ioPercent": w.IoPercent, "allIoPercent": w.AllIoPercent} {
			if err := percent("waiting."+name, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func mountPoint(p string, seen map[string]bool) error {
	switch {
	case !strings.HasPrefix(p, "/") || len(p) > maxMountPoint:
		return Invalid("%.80q is no absolute mount point of at most %d bytes", p, maxMountPoint)
	case seen[p]:
		return Invalid("the mount point %.80q is listed twice", p)
	}
	seen[p] = true
	return nil
}

// PutResources replaces what the agent of a node last measured. It is no change that anybody is told of, and takes
// no lock of the network: it is the agent's own row, and nothing else depends on it.
func (n *Nodes) PutResources(ctx context.Context, agent Agent, r apigen.AgentResources) error {
	if err := validResources(r); err != nil {
		return err
	}
	fileSystems, err := json.Marshal(r.FileSystems)
	if err != nil {
		return err
	}
	var load []byte // NULL from an agent before nodes-71
	if r.Load != nil {
		if load, err = json.Marshal(r.Load); err != nil {
			return err
		}
	}
	now := n.now()
	if err := n.contact(ctx, agent); err != nil {
		n.rememberResources(agent.id, agent.targetName, now, r)
		n.recordDisk(ctx, agent.id, r.FileSystems, now)
		return err
	}
	stored, err := store.New(n.Pool).PutNodeResources(ctx, store.PutNodeResourcesParams{
		NodeID: agent.id, SigningKey: agent.keys.Signing, ReceivedAt: now,
		MemoryTotalBytes: r.Memory.TotalBytes, MemoryAvailableBytes: r.Memory.AvailableBytes, MemoryUsedBytes: r.Memory.UsedBytes,
		CpuCores: r.Cpu.Cores, CpuBusyPercent: r.Cpu.BusyPercent, FileSystems: fileSystems, UnmeasurableMountPoints: r.UnmeasurableMountPoints, Load: load,
	})
	if err != nil {
		n.rememberResources(agent.id, agent.targetName, now, r)
		n.recordDisk(ctx, agent.id, r.FileSystems, now)
		return err
	}
	if stored == 0 {
		return ErrAgentRefused // removed or joined again since the token was checked
	}
	n.rememberResources(agent.id, agent.targetName, now, r)
	n.recordDisk(ctx, agent.id, r.FileSystems, now)
	n.tellLive() // the free memory
	return nil
}

// Resources are the last values of every node, in the order of List. Their age is by the clock of the service now.
func (n *Nodes) Resources(ctx context.Context) ([]apigen.NodeResources, error) {
	out := []apigen.NodeResources{}
	err := n.read(ctx, func(q *store.Queries) error {
		nodes, err := q.ListNodes(ctx)
		if err != nil {
			return err
		}
		rows, err := q.ListNodeResources(ctx)
		if err != nil {
			return err
		}
		byNode := make(map[string]store.NodeResource, len(rows))
		for _, row := range rows {
			byNode[row.NodeID] = row
		}
		rooms, err := q.ListRooms(ctx)
		if err != nil {
			return err
		}
		all, err := q.ListLoads(ctx)
		if err != nil {
			return err
		}
		allotmentRows, err := q.ListAllotments(ctx)
		if err != nil {
			return err
		}
		percents := make(map[nodeService]int32, len(allotmentRows))
		for _, a := range allotmentRows {
			percents[nodeService{a.NodeID, a.Service}] = a.Percent
		}
		now := n.now()
		for _, node := range nodes {
			if isPublicEndpoint(node) {
				continue
			}
			v, err := resourcesView(node, byNode, now)
			if err != nil {
				return err
			}
			v.ContainerMemory = loads(all).containerMemory(roomOf(rooms, node.ID), percents)
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

func resourcesView(node store.Node, rows map[string]store.NodeResource, now time.Time) (apigen.NodeResources, error) {
	out := apigen.NodeResources{
		NodeID: node.ID, Target: node.TargetName, State: apigen.NodeResourcesStateMissing, ReceivedAt: nil, AgeSeconds: nil,
		Memory: nil, ContainerMemory: nil, Cpu: nil, Load: nil, FileSystems: []apigen.FileSystemUsage{}, UnmeasurableMountPoints: []string{},
	}
	row, ok := rows[node.ID]
	if !ok {
		return out, nil
	}
	if err := json.Unmarshal(row.FileSystems, &out.FileSystems); err != nil {
		return out, err
	}
	if row.Load != nil {
		if err := json.Unmarshal(row.Load, &out.Load); err != nil {
			return out, err
		}
	}
	age := max(now.Sub(row.ReceivedAt), 0) // a clock that was set back
	seconds := int64(age / time.Second)
	out.State = apigen.NodeResourcesStateCurrent
	if age > resourcesFresh {
		out.State = apigen.NodeResourcesStateOutOfDate
	}
	out.ReceivedAt, out.AgeSeconds = &row.ReceivedAt, &seconds
	out.Memory = &apigen.MemoryUsage{TotalBytes: row.MemoryTotalBytes, AvailableBytes: row.MemoryAvailableBytes, UsedBytes: row.MemoryUsedBytes}
	out.Cpu = &apigen.CpuUsage{Cores: row.CpuCores, BusyPercent: row.CpuBusyPercent}
	if row.UnmeasurableMountPoints != nil {
		out.UnmeasurableMountPoints = row.UnmeasurableMountPoints
	}
	return out, nil
}
