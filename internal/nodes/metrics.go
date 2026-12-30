package nodes

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// OTel gauges exported under _service/nodes-control (nodes-142). Every node agent sends memory,
// CPU, load and file-system figures every 15 seconds (PutResources). Only nodes whose last reading
// is within resourcesFresh (1m) are exported so offline nodes drop out cleanly.
const (
	storageMountTarget = "/var/lib/docker"
	metricsReadTimeout = 2 * time.Second

	MetricStorageFree         = "qits.node.storage.free"
	MetricStorageUsed         = "qits.node.storage.used"
	MetricStorageTotal        = "qits.node.storage.total"
	MetricStorageFreeRatio    = "qits.node.storage.free.ratio"
	MetricStorageFreeMin      = "qits.nodes.storage.free.min"
	MetricStorageFreeRatioMin = "qits.nodes.storage.free.ratio.min"

	MetricCPULoad              = "qits.node.cpu.load"
	MetricCPUCount             = "qits.node.cpu.count"
	MetricCPUUseRatio          = "qits.node.cpu.use.ratio"
	MetricCPUPressureSomeRatio = "qits.node.cpu.pressure.some.ratio"
	MetricIOPressureFullRatio  = "qits.node.io.pressure.full.ratio"

	MetricMemoryTotal          = "qits.node.memory.total"
	MetricMemoryUsed           = "qits.node.memory.used"
	MetricMemoryAvailable      = "qits.node.memory.available"
	MetricMemoryAvailableRatio = "qits.node.memory.available.ratio"

	AttrNodeName = "node.name"
	AttrNodeID   = "node.id"
)

// StorageReading is the file system backing /var/lib/docker on one node.
type StorageReading struct {
	UsedBytes  int64
	FreeBytes  int64
	TotalBytes int64
	FreeRatio  float64
}

// MemoryReading is one node's memory as its agent last reported it.
type MemoryReading struct {
	TotalBytes     int64
	UsedBytes      int64
	AvailableBytes int64
	AvailableRatio float64
}

// NodeMetricReading is one fresh node's resource figures as exported to OTel.
type NodeMetricReading struct {
	NodeID               string
	NodeName             string
	ReceivedAt           time.Time
	Storage              *StorageReading
	CPULoad              *float64
	CPUCores             *int64
	CPUUseRatio          *float64
	CPUPressureSomeRatio *float64
	IOPressureFullRatio  *float64
	Memory               *MemoryReading
}

type cachedResources struct {
	targetName string
	receivedAt time.Time
	resources  apigen.AgentResources
}

type nodeMetricSnapshot struct {
	targetName      string
	receivedAt      time.Time
	memoryTotal     int64
	memoryAvailable int64
	memoryUsed      int64
	cpuCores        int32
	cpuBusyPercent  *float64
	load            *apigen.MachineLoad
	fileSystems     []apigen.FileSystemUsage
}

// SelectStorageFileSystem picks the file system backing /var/lib/docker: the longest path-boundary
// mount-point prefix of /var/lib/docker with SizeBytes > 0. This ignores unrelated small mounts
// such as /boot/efi.
func SelectStorageFileSystem(fileSystems []apigen.FileSystemUsage) (StorageReading, bool) {
	var best *apigen.FileSystemUsage
	bestLen := -1
	for i := range fileSystems {
		f := &fileSystems[i]
		if f.SizeBytes <= 0 {
			continue
		}
		mp := normalizeMountPoint(f.MountPoint)
		if !isMountPrefix(mp, storageMountTarget) {
			continue
		}
		if len(mp) > bestLen {
			best = f
			bestLen = len(mp)
		}
	}
	if best == nil {
		return StorageReading{}, false
	}
	used := min(max(best.UsedBytes, 0), best.SizeBytes)
	free := best.SizeBytes - used
	return StorageReading{
		UsedBytes:  used,
		FreeBytes:  free,
		TotalBytes: best.SizeBytes,
		FreeRatio:  float64(free) / float64(best.SizeBytes),
	}, true
}

func normalizeMountPoint(mp string) string {
	if mp == "" {
		return ""
	}
	trimmed := strings.TrimRight(mp, "/")
	if trimmed == "" {
		return "/"
	}
	return trimmed
}

func isMountPrefix(mountPoint, target string) bool {
	if mountPoint == "/" {
		return strings.HasPrefix(target, "/")
	}
	return mountPoint == target || strings.HasPrefix(target, mountPoint+"/")
}

// rememberResources keeps the newest resource reading per node in memory so gauges still export
// fresh readings even if Postgres refuses writes during a full-disk incident.
func (n *Nodes) rememberResources(nodeID, targetName string, receivedAt time.Time, r apigen.AgentResources) {
	copied := r
	if len(r.FileSystems) > 0 {
		copied.FileSystems = append([]apigen.FileSystemUsage(nil), r.FileSystems...)
	}
	n.lastResourcesMu.Lock()
	defer n.lastResourcesMu.Unlock()
	if n.lastResources == nil {
		n.lastResources = map[string]cachedResources{}
	}
	if cur, ok := n.lastResources[nodeID]; ok && receivedAt.Before(cur.receivedAt) {
		return
	}
	if targetName == "" {
		targetName = n.lastResources[nodeID].targetName
	}
	n.lastResources[nodeID] = cachedResources{
		targetName: targetName,
		receivedAt: receivedAt,
		resources:  copied,
	}
}

// NodeMetricReadings returns the fresh resource readings for every node at now, sorted by name.
// It reads from Postgres (with a 2 s timeout) so all replicas see every node, merged with the
// in-memory last-seen cache (picking the newer receivedAt per node) so readings survive DB outage.
func (n *Nodes) NodeMetricReadings(ctx context.Context, now time.Time) []NodeMetricReading {
	names := map[string]string{}
	snaps := map[string]nodeMetricSnapshot{}

	if n.Pool != nil {
		readCtx, cancel := context.WithTimeout(ctx, metricsReadTimeout)
		err := n.read(readCtx, func(q *store.Queries) error {
			nodeRows, err := q.ListNodes(readCtx)
			if err != nil {
				return err
			}
			for _, nr := range nodeRows {
				if isPublicEndpoint(nr) {
					continue
				}
				names[nr.ID] = nr.TargetName
			}
			resRows, err := q.ListNodeResources(readCtx)
			if err != nil {
				return err
			}
			for _, row := range resRows {
				var fss []apigen.FileSystemUsage
				if len(row.FileSystems) > 0 {
					if err := json.Unmarshal(row.FileSystems, &fss); err != nil {
						continue
					}
				}
				var load *apigen.MachineLoad
				if len(row.Load) > 0 {
					if err := json.Unmarshal(row.Load, &load); err != nil {
						continue
					}
				}
				snaps[row.NodeID] = nodeMetricSnapshot{
					targetName:      names[row.NodeID],
					receivedAt:      row.ReceivedAt,
					memoryTotal:     row.MemoryTotalBytes,
					memoryAvailable: row.MemoryAvailableBytes,
					memoryUsed:      row.MemoryUsedBytes,
					cpuCores:        row.CpuCores,
					cpuBusyPercent:  row.CpuBusyPercent,
					load:            load,
					fileSystems:     fss,
				}
			}
			return nil
		})
		cancel()
		if err != nil && n.Log != nil {
			n.Log.WarnContext(ctx, "node metrics could not read the database; using in-memory readings", "error", err)
		}
	}

	n.lastResourcesMu.Lock()
	for id, c := range n.lastResources {
		cur, ok := snaps[id]
		if !ok || c.receivedAt.After(cur.receivedAt) {
			name := names[id]
			if name == "" {
				name = c.targetName
			}
			snaps[id] = nodeMetricSnapshot{
				targetName:      name,
				receivedAt:      c.receivedAt,
				memoryTotal:     c.resources.Memory.TotalBytes,
				memoryAvailable: c.resources.Memory.AvailableBytes,
				memoryUsed:      c.resources.Memory.UsedBytes,
				cpuCores:        c.resources.Cpu.Cores,
				cpuBusyPercent:  c.resources.Cpu.BusyPercent,
				load:            c.resources.Load,
				fileSystems:     c.resources.FileSystems,
			}
		} else if cur.targetName == "" && c.targetName != "" {
			cur.targetName = c.targetName
			snaps[id] = cur
		}
	}
	n.lastResourcesMu.Unlock()

	out := make([]NodeMetricReading, 0, len(snaps))
	for id, s := range snaps {
		if now.Sub(s.receivedAt) > resourcesFresh {
			continue
		}
		name := names[id]
		if name == "" {
			name = s.targetName
		}
		if name == "" {
			name = id
		}
		r := NodeMetricReading{
			NodeID:     id,
			NodeName:   name,
			ReceivedAt: s.receivedAt,
		}
		if st, ok := SelectStorageFileSystem(s.fileSystems); ok {
			r.Storage = &st
		}
		if s.cpuCores > 0 {
			cores := int64(s.cpuCores)
			r.CPUCores = &cores
		}
		if s.load != nil {
			if s.load.Average != nil {
				v := s.load.Average.OneMinute
				r.CPULoad = &v
			}
			if s.load.Busy != nil {
				v := s.load.Busy.Percent / 100
				r.CPUUseRatio = &v
			}
			if s.load.Waiting != nil {
				if s.load.Waiting.CpuPercent != nil {
					v := *s.load.Waiting.CpuPercent / 100
					r.CPUPressureSomeRatio = &v
				}
				if s.load.Waiting.AllIoPercent != nil {
					v := *s.load.Waiting.AllIoPercent / 100
					r.IOPressureFullRatio = &v
				}
			}
		}
		if r.CPUUseRatio == nil && s.cpuBusyPercent != nil {
			v := *s.cpuBusyPercent / 100
			r.CPUUseRatio = &v
		}
		if s.memoryTotal > 0 {
			r.Memory = &MemoryReading{
				TotalBytes:     s.memoryTotal,
				UsedBytes:      s.memoryUsed,
				AvailableBytes: s.memoryAvailable,
				AvailableRatio: float64(s.memoryAvailable) / float64(s.memoryTotal),
			}
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].NodeName != out[j].NodeName {
			return out[i].NodeName < out[j].NodeName
		}
		return out[i].NodeID < out[j].NodeID
	})
	return out
}

// LowestNodeStorage returns the lowest free bytes and lowest free ratio across readings with a
// storage reading. ok is false when none has storage.
func LowestNodeStorage(readings []NodeMetricReading) (byBytes, byRatio StorageReading, ok bool) {
	for _, r := range readings {
		if r.Storage == nil {
			continue
		}
		if !ok {
			byBytes, byRatio, ok = *r.Storage, *r.Storage, true
			continue
		}
		if r.Storage.FreeBytes < byBytes.FreeBytes {
			byBytes = *r.Storage
		}
		if r.Storage.FreeRatio < byRatio.FreeRatio {
			byRatio = *r.Storage
		}
	}
	return byBytes, byRatio, ok
}

// RegisterMetrics registers the disk, processor/load/PSI, and memory observable gauges on meter.
// now defaults to n.now.
func (n *Nodes) RegisterMetrics(meter metric.Meter, now func() time.Time) (metric.Registration, error) {
	if now == nil {
		now = n.now
	}
	storageFree, err := meter.Int64ObservableGauge(MetricStorageFree, metric.WithUnit("By"),
		metric.WithDescription("Bytes free on the file system backing /var/lib/docker, per node"))
	if err != nil {
		return nil, err
	}
	storageUsed, err := meter.Int64ObservableGauge(MetricStorageUsed, metric.WithUnit("By"),
		metric.WithDescription("Bytes used on the file system backing /var/lib/docker, per node"))
	if err != nil {
		return nil, err
	}
	storageTotal, err := meter.Int64ObservableGauge(MetricStorageTotal, metric.WithUnit("By"),
		metric.WithDescription("Size of the file system backing /var/lib/docker, per node"))
	if err != nil {
		return nil, err
	}
	storageFreeRatio, err := meter.Float64ObservableGauge(MetricStorageFreeRatio, metric.WithUnit("1"),
		metric.WithDescription("Share of the file system backing /var/lib/docker that is free, per node"))
	if err != nil {
		return nil, err
	}
	storageFreeMin, err := meter.Int64ObservableGauge(MetricStorageFreeMin, metric.WithUnit("By"),
		metric.WithDescription("The fewest bytes free on any node's disk backing /var/lib/docker"))
	if err != nil {
		return nil, err
	}
	storageFreeRatioMin, err := meter.Float64ObservableGauge(MetricStorageFreeRatioMin, metric.WithUnit("1"),
		metric.WithDescription("The lowest free share of any node's disk backing /var/lib/docker"))
	if err != nil {
		return nil, err
	}

	cpuLoad, err := meter.Float64ObservableGauge(MetricCPULoad, metric.WithUnit("1"),
		metric.WithDescription("Load average of one minute, per node; it counts what waits for a disk too"))
	if err != nil {
		return nil, err
	}
	cpuCount, err := meter.Int64ObservableGauge(MetricCPUCount, metric.WithUnit("{cpu}"),
		metric.WithDescription("Online CPUs, per node"))
	if err != nil {
		return nil, err
	}
	cpuUseRatio, err := meter.Float64ObservableGauge(MetricCPUUseRatio, metric.WithUnit("1"),
		metric.WithDescription("Share of CPU time in use over the last 30 seconds, per node; waiting for a disk is not use"))
	if err != nil {
		return nil, err
	}
	cpuPressureSome, err := meter.Float64ObservableGauge(MetricCPUPressureSomeRatio, metric.WithUnit("1"),
		metric.WithDescription("Share of time in which at least one process waited for a CPU, per node"))
	if err != nil {
		return nil, err
	}
	ioPressureFull, err := meter.Float64ObservableGauge(MetricIOPressureFullRatio, metric.WithUnit("1"),
		metric.WithDescription("Share of time in which all processes with work to do waited for a disk, per node"))
	if err != nil {
		return nil, err
	}

	memTotal, err := meter.Int64ObservableGauge(MetricMemoryTotal, metric.WithUnit("By"),
		metric.WithDescription("Total memory of the machine, per node"))
	if err != nil {
		return nil, err
	}
	memUsed, err := meter.Int64ObservableGauge(MetricMemoryUsed, metric.WithUnit("By"),
		metric.WithDescription("Used memory of the machine, per node"))
	if err != nil {
		return nil, err
	}
	memAvail, err := meter.Int64ObservableGauge(MetricMemoryAvailable, metric.WithUnit("By"),
		metric.WithDescription("Available memory of the machine, per node"))
	if err != nil {
		return nil, err
	}
	memAvailRatio, err := meter.Float64ObservableGauge(MetricMemoryAvailableRatio, metric.WithUnit("1"),
		metric.WithDescription("Share of the machine's memory that is available, per node"))
	if err != nil {
		return nil, err
	}

	return meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		readings := n.NodeMetricReadings(ctx, now())
		for _, r := range readings {
			attrs := metric.WithAttributes(
				attribute.String(AttrNodeName, r.NodeName),
				attribute.String(AttrNodeID, r.NodeID))
			if r.Storage != nil {
				o.ObserveInt64(storageFree, r.Storage.FreeBytes, attrs)
				o.ObserveInt64(storageUsed, r.Storage.UsedBytes, attrs)
				o.ObserveInt64(storageTotal, r.Storage.TotalBytes, attrs)
				o.ObserveFloat64(storageFreeRatio, r.Storage.FreeRatio, attrs)
			}
			if r.CPULoad != nil {
				o.ObserveFloat64(cpuLoad, *r.CPULoad, attrs)
			}
			if r.CPUCores != nil {
				o.ObserveInt64(cpuCount, *r.CPUCores, attrs)
			}
			if r.CPUUseRatio != nil {
				o.ObserveFloat64(cpuUseRatio, *r.CPUUseRatio, attrs)
			}
			if r.CPUPressureSomeRatio != nil {
				o.ObserveFloat64(cpuPressureSome, *r.CPUPressureSomeRatio, attrs)
			}
			if r.IOPressureFullRatio != nil {
				o.ObserveFloat64(ioPressureFull, *r.IOPressureFullRatio, attrs)
			}
			if r.Memory != nil {
				o.ObserveInt64(memTotal, r.Memory.TotalBytes, attrs)
				o.ObserveInt64(memUsed, r.Memory.UsedBytes, attrs)
				o.ObserveInt64(memAvail, r.Memory.AvailableBytes, attrs)
				o.ObserveFloat64(memAvailRatio, r.Memory.AvailableRatio, attrs)
			}
		}
		if byBytes, byRatio, ok := LowestNodeStorage(readings); ok {
			o.ObserveInt64(storageFreeMin, byBytes.FreeBytes)
			o.ObserveFloat64(storageFreeRatioMin, byRatio.FreeRatio)
		}
		return nil
	}, storageFree, storageUsed, storageTotal, storageFreeRatio, storageFreeMin, storageFreeRatioMin,
		cpuLoad, cpuCount, cpuUseRatio, cpuPressureSome, ioPressureFull,
		memTotal, memUsed, memAvail, memAvailRatio)
}
