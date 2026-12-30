package nodes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// UsageSeriesKeep is how long ended (or stale) container usage series stay readable (qits-5973).
	UsageSeriesKeep = 24 * time.Hour
	// maxUsageSeriesPoints caps stored points per container; when exceeded, everySeconds doubles.
	maxUsageSeriesPoints = 200
	// baseUsageEverySeconds is the initial 5 s sampling interval.
	baseUsageEverySeconds int32 = 5
)

// ErrOtherContainer is returned when a service client requests the usage series of a container owned by another service.
var ErrOtherContainer = refusal("other-container", "another service owns this container")

// mergeUsagePoint combines two consecutive points (a older, b newer), keeping b's timestamp and
// running totals while preserving the peak container and node memory across both.
func mergeUsagePoint(a, b apigen.ContainerUsagePoint) apigen.ContainerUsagePoint {
	out := b
	out.MemoryBytes = higher(a.MemoryBytes, b.MemoryBytes)
	out.NodeMemoryBytes = higher(a.NodeMemoryBytes, b.NodeMemoryBytes)
	return out
}

// appendUsagePoints appends incoming 5 s points to existing, deduplicating timestamps <= last,
// folding into the current interval when already thinned, and doubling everySeconds until at most
// maxUsageSeriesPoints remain while preserving peak memory and the newest/closing sample.
func appendUsagePoints(existing []apigen.ContainerUsagePoint, everySeconds int32, incoming []apigen.ContainerUsagePoint) ([]apigen.ContainerUsagePoint, int32) {
	if everySeconds < baseUsageEverySeconds {
		everySeconds = baseUsageEverySeconds
	}
	if len(incoming) == 0 {
		if existing == nil {
			return []apigen.ContainerUsagePoint{}, everySeconds
		}
		return existing, everySeconds
	}
	sorted := slices.Clone(incoming)
	slices.SortStableFunc(sorted, func(a, b apigen.ContainerUsagePoint) int {
		return cmp.Compare(a.At.UnixNano(), b.At.UnixNano())
	})
	points := existing
	if points == nil {
		points = make([]apigen.ContainerUsagePoint, 0, len(sorted))
	}
	interval := time.Duration(everySeconds) * time.Second
	for _, p := range sorted {
		p.At = p.At.UTC()
		n := len(points)
		if n == 0 {
			points = append(points, p)
			continue
		}
		if !p.At.After(points[n-1].At) {
			continue
		}
		if everySeconds > baseUsageEverySeconds && n >= 2 && p.At.Sub(points[n-2].At) <= interval {
			points[n-1] = mergeUsagePoint(points[n-1], p)
			continue
		}
		points = append(points, p)
	}
	for len(points) > maxUsageSeriesPoints {
		everySeconds *= 2
		thinned := make([]apigen.ContainerUsagePoint, 0, (len(points)+1)/2)
		for i := 0; i < len(points); i += 2 {
			if i+1 < len(points) {
				thinned = append(thinned, mergeUsagePoint(points[i], points[i+1]))
			} else {
				thinned = append(thinned, points[i])
			}
		}
		points = thinned
	}
	return points, everySeconds
}

// recordSeries stores incoming 5 s series batches for managed containers.
func (n *Nodes) recordSeries(ctx context.Context, nodeName string, known map[string]store.ListContainerReferencesRow, series []apigen.AgentContainerSeries, now time.Time) error {
	if n.Pool == nil || len(series) == 0 {
		return nil
	}
	for _, s := range series {
		if err := n.recordOneSeries(ctx, nodeName, known, s, now); err != nil {
			return err
		}
	}
	return nil
}

func (n *Nodes) recordOneSeries(ctx context.Context, nodeName string, known map[string]store.ListContainerReferencesRow, s apigen.AgentContainerSeries, now time.Time) error {
	tx, err := n.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	q := store.New(tx)

	var (
		existingPoints []apigen.ContainerUsagePoint
		everySeconds   = baseUsageEverySeconds
		ownerService   *string
	)
	if row, ok := known[s.Container]; ok {
		ownerService = row.Owner
	}
	existing, err := q.GetContainerUsageSeriesForUpdate(ctx, s.Container)
	switch {
	case err == nil:
		if ownerService == nil {
			ownerService = existing.OwnerService
		}
		everySeconds = existing.EverySeconds
		if len(existing.Points) > 0 {
			_ = json.Unmarshal(existing.Points, &existingPoints)
		}
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return err
	}

	merged, everySeconds := appendUsagePoints(existingPoints, everySeconds, s.Points)
	rawPoints, err := json.Marshal(merged)
	if err != nil {
		return err
	}
	if err := q.UpsertContainerUsageSeries(ctx, store.UpsertContainerUsageSeriesParams{
		ContainerID:     s.Container,
		OwnerService:    ownerService,
		Node:            nodeName,
		Cores:           s.Cores,
		NodeMemoryBytes: s.NodeMemoryBytes,
		DiskMeasured:    s.DiskMeasured,
		EverySeconds:    everySeconds,
		Points:          rawPoints,
		StartedAt:       s.StartedAt.UTC(),
		UpdatedAt:       now,
		EndedAt:         utcPtr(s.EndedAt),
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// ContainerUsage returns the stored 5 s usage series of a managed container, filtered to [from, to].
// When onlyOwner is non-empty, the caller is a service client and may only read containers it owns.
func (n *Nodes) ContainerUsage(ctx context.Context, rawID, onlyOwner string, from, to *time.Time) (out apigen.ContainerUsageSeries, err error) {
	id, ok := containerID(rawID)
	if !ok {
		return out, Invalid("the id of a container is a UUID")
	}
	if from != nil && to != nil && from.After(*to) {
		return out, Invalid("from must not be after to")
	}
	cutoff := n.now().UTC().Add(-UsageSeriesKeep)
	err = n.read(ctx, func(q *store.Queries) error {
		row, err := q.GetContainerUsageSeries(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			// Fall back to the container table so a newly created container before its first
			// usage flush still enforces ownership and answers 200 with empty points.
			c, cerr := q.GetContainer(ctx, id)
			if errors.Is(cerr, pgx.ErrNoRows) {
				return ErrUnknownContainer
			}
			if cerr != nil {
				return cerr
			}
			if onlyOwner != "" && deref(c.Owner) != onlyOwner {
				return ErrOtherContainer
			}
			node, nerr := q.GetNode(ctx, c.NodeID)
			if nerr != nil {
				return nerr
			}
			out = apigen.ContainerUsageSeries{
				ContainerID:     id,
				Node:            node.TargetName,
				Cores:           nil,
				NodeMemoryBytes: nil,
				DiskMeasured:    false,
				EndedAt:         nil,
				EverySeconds:    baseUsageEverySeconds,
				Points:          []apigen.ContainerUsagePoint{},
			}
			return nil
		}
		if err != nil {
			return err
		}
		ref := row.UpdatedAt
		if row.EndedAt != nil {
			ref = *row.EndedAt
		}
		if ref.Before(cutoff) {
			return ErrUnknownContainer
		}
		if onlyOwner != "" && deref(row.OwnerService) != onlyOwner {
			return ErrOtherContainer
		}
		var all []apigen.ContainerUsagePoint
		if len(row.Points) > 0 {
			if err := json.Unmarshal(row.Points, &all); err != nil {
				return err
			}
		}
		filtered := make([]apigen.ContainerUsagePoint, 0, len(all))
		for _, p := range all {
			if from != nil && p.At.Before(*from) {
				continue
			}
			if to != nil && p.At.After(*to) {
				continue
			}
			filtered = append(filtered, p)
		}
		out = apigen.ContainerUsageSeries{
			ContainerID:     row.ContainerID,
			Node:            row.Node,
			Cores:           row.Cores,
			NodeMemoryBytes: row.NodeMemoryBytes,
			DiskMeasured:    row.DiskMeasured,
			EndedAt:         utcPtr(row.EndedAt),
			EverySeconds:    row.EverySeconds,
			Points:          filtered,
		}
		return nil
	})
	return out, err
}

// PruneUsageSeries deletes container usage series older than UsageSeriesKeep.
func (n *Nodes) PruneUsageSeries(ctx context.Context) error {
	cutoff := n.now().UTC().Add(-UsageSeriesKeep)
	return store.New(n.Pool).PruneContainerUsageSeries(ctx, &cutoff)
}

// KeepUsageSeriesPruned prunes expired container usage series periodically until ctx ends.
func (n *Nodes) KeepUsageSeriesPruned(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if err := n.PruneUsageSeries(ctx); err != nil && ctx.Err() == nil && n.Log != nil {
			n.Log.WarnContext(ctx, "old container usage series cannot be pruned now", "error", err)
		}
	}
}
