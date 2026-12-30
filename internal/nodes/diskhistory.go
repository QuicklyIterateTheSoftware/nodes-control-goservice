package nodes

import (
	"context"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// The history of every node's free disk backing /var/lib/docker (nodes-142), GET
// /nodes/api/nodes/{node}/disk-history: the lowest free bytes in each DiskHistoryInterval, kept
// for DiskHistoryKeep. A node that reports nothing gets no rows.
const (
	DiskHistoryInterval     = 5 * time.Minute
	DiskHistoryKeep         = 10 * 24 * time.Hour
	DiskHistoryMinHours     = 1
	DiskHistoryMaxHours     = 240
	DiskHistoryDefaultHours = 24

	// diskHistoryStep is how far the free disk falls below what is stored before the running
	// interval is written again. What is left is written with the next interval's first report.
	diskHistoryStep = int64(1) << 30
	// diskHistoryUnwritten is how many intervals of a node wait for a database that takes no
	// writes, as when its own disk is full: a day.
	diskHistoryUnwritten = int(24 * time.Hour / DiskHistoryInterval)
	diskHistoryTimeout   = 2 * time.Second
)

// diskLow is the lowest free disk of one node in the interval that starts at at.
type diskLow struct {
	at          time.Time
	free, total int64
	stored      bool
	storedFree  int64
}

// diskHistory holds per node the running interval, last, and before it those not written yet.
type diskHistory struct {
	mu      sync.Mutex
	lows    map[string][]diskLow
	failing bool
}

// observe takes a report in and answers what to write now.
func (h *diskHistory) observe(nodeID string, free, total int64, now time.Time) []diskLow {
	at := now.UTC().Truncate(DiskHistoryInterval)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lows == nil {
		h.lows = map[string][]diskLow{}
	}
	lows := h.lows[nodeID]
	if n := len(lows); n == 0 || lows[n-1].at.Before(at) {
		lows = append(lows, diskLow{at: at, free: free, total: total})
	} else if last := &lows[n-1]; free < last.free {
		last.free, last.total = free, total
	}
	var due, keep []diskLow
	for i, l := range lows {
		running := i == len(lows)-1
		switch {
		case !l.stored, l.free < l.storedFree && (!running || l.storedFree-l.free >= diskHistoryStep):
			due = append(due, l)
		case !running:
			continue // over, and stored as it is
		}
		keep = append(keep, l)
	}
	h.lows[nodeID] = keep[max(0, len(keep)-diskHistoryUnwritten):]
	return due
}

// wrote notes that l is stored.
func (h *diskHistory) wrote(nodeID string, l diskLow) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range h.lows[nodeID] {
		if have := &h.lows[nodeID][i]; have.at.Equal(l.at) {
			have.stored, have.storedFree = true, l.free
		}
	}
}

// turned notes whether the last write failed, and answers whether that is new.
func (h *diskHistory) turned(failing bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	was := h.failing
	h.failing = failing
	return was != failing
}

// recordDisk keeps a report's disk in the history. What cannot be written now is tried again with
// the node's next report. Non-fatal to PutResources.
func (n *Nodes) recordDisk(ctx context.Context, nodeID string, fileSystems []apigen.FileSystemUsage, now time.Time) {
	st, ok := SelectStorageFileSystem(fileSystems)
	if !ok {
		return
	}
	due := n.disks.observe(nodeID, st.FreeBytes, st.TotalBytes, now)
	if len(due) == 0 || n.Pool == nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, diskHistoryTimeout)
	defer cancel()
	q := store.New(n.Pool)
	for _, l := range due {
		if err := q.RecordNodeDiskLow(writeCtx, store.RecordNodeDiskLowParams{
			NodeID: nodeID, At: l.at, LowestFreeBytes: l.free, TotalBytes: l.total,
		}); err != nil {
			if n.disks.turned(true) && n.Log != nil {
				n.Log.WarnContext(ctx, "the disk history cannot be written; it is tried again with every report", "node", nodeID, "error", err)
			}
			return
		}
		n.disks.wrote(nodeID, l)
	}
	n.disks.turned(false)
}

// DiskHistory is the stored disk history of a node over the last hours, oldest first.
func (n *Nodes) DiskHistory(ctx context.Context, target string, hours int) (out apigen.NodeDiskHistory, err error) {
	if hours < DiskHistoryMinHours || hours > DiskHistoryMaxHours {
		return out, Invalid("hours is %d, not %d to %d", hours, DiskHistoryMinHours, DiskHistoryMaxHours)
	}
	since := n.now().UTC().Add(-time.Duration(hours) * time.Hour)
	err = n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err != nil {
			return err
		}
		rows, err := q.ListNodeDiskHistory(ctx, store.ListNodeDiskHistoryParams{NodeID: node.ID, At: since})
		if err != nil {
			return err
		}
		out = apigen.NodeDiskHistory{
			NodeID: node.ID,
			Name:   node.TargetName,
			Points: make([]apigen.NodeDiskPoint, 0, len(rows)),
		}
		for _, r := range rows {
			out.Points = append(out.Points, apigen.NodeDiskPoint{
				At:              r.At.UTC(),
				LowestFreeBytes: r.LowestFreeBytes,
				TotalBytes:      r.TotalBytes,
			})
		}
		return nil
	})
	return out, err
}

// PruneDiskHistory deletes disk history rows older than DiskHistoryKeep.
func (n *Nodes) PruneDiskHistory(ctx context.Context) error {
	return store.New(n.Pool).PruneNodeDiskHistory(ctx, n.now().UTC().Add(-DiskHistoryKeep))
}

// KeepDiskHistoryPruned prunes old disk history rows every so often, until ctx ends.
func (n *Nodes) KeepDiskHistoryPruned(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if err := n.PruneDiskHistory(ctx); err != nil && ctx.Err() == nil && n.Log != nil {
			n.Log.WarnContext(ctx, "old disk history cannot be pruned now", "error", err)
		}
	}
}
