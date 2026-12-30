package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// What happens to a node and is told by an event of its own (nodes-144, docs/contract.md section 11.2). Each is written in the transaction that finds
// it out, in the table happening, and published from there: it is not lost when the service stops, and a second try is the same event.

// The events.
const (
	NodeLost               = "NodeLost"
	NodeBack               = "NodeBack"
	NodeMaintenanceStarted = "NodeMaintenanceStarted"
	NodeMaintenanceEnded   = "NodeMaintenanceEnded"
	NodeOomKilled          = "NodeContainerOomKilled"
)

const (
	// memoryKillsEvery is how often a container or a service is told at most that it was killed for memory: one that starts again and again would else be
	// told each time.
	memoryKillsEvery = 10 * time.Minute
	// newsFor is how old a kill can be that a node reports for the first time.
	newsFor = time.Hour
	// happeningsFor is how long what was told is kept, for memoryKillsEvery.
	happeningsFor = 24 * time.Hour
)

// Happening is an event as it is published.
type Happening struct {
	ID, Name, Description string
	OccurredAt            time.Time
	Payload               json.RawMessage
}

// The payloads (docs/contract.md).

type nodeNamed struct {
	NodeID   string `json:"nodeId"`
	NodeName string `json:"nodeName"`
}

type heldNow struct {
	Since  time.Time  `json:"since"`
	Until  *time.Time `json:"until"`
	Reason *string    `json:"reason"`
}

type nodeLost struct {
	nodeNamed
	LastContactAt time.Time `json:"lastContactAt"`
	Maintenance   *heldNow  `json:"maintenance"`
}

type nodeBack struct {
	nodeNamed
	LostSince   time.Time `json:"lostSince"`
	BackAt      time.Time `json:"backAt"`
	Maintenance *heldNow  `json:"maintenance"`
}

type maintenanceStarted struct {
	nodeNamed
	StartedAt  time.Time                    `json:"startedAt"`
	Until      *time.Time                   `json:"until"`
	Reason     *string                      `json:"reason"`
	Containers apigen.MaintenanceContainers `json:"containers"`
	StartedBy  *string                      `json:"startedBy"`
}

type maintenanceEnded struct {
	nodeNamed
	EndedAt time.Time `json:"endedAt"`
	EndedBy *string   `json:"endedBy"`
}

type outOfMemory struct {
	nodeNamed
	ContainerID *string   `json:"containerId"`
	Reference   *string   `json:"reference"`
	ServiceID   *string   `json:"serviceId"`
	ServiceName *string   `json:"serviceName"`
	Consumer    *string   `json:"consumer"`
	MemoryMb    *int32    `json:"memoryMb"`
	Runs        bool      `json:"runs"`
	KilledAt    time.Time `json:"killedAt"`
}

func (s *windowSpan) heldNow() *heldNow {
	if s == nil {
		return nil
	}
	return &heldNow{Since: s.from, Until: s.until, Reason: s.reason}
}

// happens writes an event about something, to be told once this transaction is done.
func (n *Nodes) happens(ctx context.Context, q *store.Queries, name, about string, at time.Time, payload any, words string, args ...any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	text := fmt.Sprintf(words, args...)
	n.Log.InfoContext(ctx, text, "event", name, "id", id.String())
	return q.InsertHappening(ctx, store.InsertHappeningParams{ID: id.String(), Name: name, About: about, OccurredAt: at.UTC().Truncate(time.Microsecond),
		Description: text, Payload: raw, WrittenAt: n.now()})
}

// tellHappened is TellHappenings right after a write, which does not fail when nobody can be told now.
func (n *Nodes) tellHappened(ctx context.Context) {
	if err := n.TellHappenings(ctx); err != nil {
		n.Log.WarnContext(ctx, "what happened to a node cannot be told now; KeepTelling tries again", "error", err)
	}
}

// TellHappenings publishes the events that are due, in their order. Each stays due until it is published. After a crash in between it is published
// again with the same id, which qits-events takes as the same event.
func (n *Nodes) TellHappenings(ctx context.Context) error {
	if due, err := store.New(n.Pool).AnyHappeningDue(ctx); err != nil || !due {
		return err
	}
	dbtx, err := n.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // after a commit there is nothing to roll back
	q := store.New(dbtx)
	rows, err := q.LockDueHappenings(ctx) // another task may be at it: then this one waits, and finds them told
	if err != nil {
		return err
	}
	var failed error
	for _, row := range rows {
		if err := n.Happened(ctx, Happening{ID: row.ID, Name: row.Name, Description: row.Description, OccurredAt: row.OccurredAt, Payload: row.Payload}); err != nil {
			failed = fmt.Errorf("%s of %s: %w", row.Name, row.About, err)
			break
		}
		if err := q.SetHappeningTold(ctx, store.SetHappeningToldParams{ID: row.ID, Now: n.now()}); err != nil {
			return err
		}
	}
	return errors.Join(failed, dbtx.Commit(ctx))
}

// killedForMemory tells that a container was killed for memory, or something in it.
func (n *Nodes) killedForMemory(ctx context.Context, w *work, about string, kill outOfMemory) error {
	if told, err := w.HappenedSince(ctx, store.HappenedSinceParams{Name: NodeOomKilled, About: about, After: n.now().Add(-memoryKillsEvery)}); err != nil || told {
		return err
	}
	node, err := w.GetNode(ctx, kill.NodeID)
	if err != nil {
		return err
	}
	kill.NodeName = node.TargetName
	what := "a swarm task"
	switch {
	case kill.ServiceName != nil:
		what = "the service " + *kill.ServiceName
	case kill.Reference != nil:
		what = "the container " + *kill.Reference
	case kill.ContainerID != nil:
		what = "the container " + *kill.ContainerID
	}
	w.happened = true
	return n.happens(ctx, w.Queries, NodeOomKilled, about, kill.KilledAt, kill, "%s on %s needed more memory than it may have", what, node.TargetName)
}

// containerKilled looks whether a report says that a container was killed for memory since it was last reported. Docker says so until the container
// starts again, also of one that runs on because only a process in it was killed. before is nil for one that was never reported.
func (n *Nodes) containerKilled(ctx context.Context, w *work, before *store.ReportedContainer, row store.ReportedContainer) error {
	at := n.now()
	if row.FinishedAt != nil {
		at = *row.FinishedAt
	}
	if !row.OutOfMemory || before != nil && before.OutOfMemory && before.Generation == row.Generation && sameTime(before.StartedAt, row.StartedAt) ||
		n.now().Sub(at) > newsFor {
		return nil
	}
	kill := outOfMemory{nodeNamed: nodeNamed{NodeID: row.NodeID}, ContainerID: &row.ID, Consumer: row.Consumer, Runs: row.State == apigen.ReportedContainerStateRunning.String(), KilledAt: at}
	switch c, err := w.GetContainer(ctx, row.ID); {
	case err == nil:
		kill.Consumer, kill.Reference, kill.MemoryMb = &c.Consumer, c.Reference, &c.MemoryMb
	case !errors.Is(err, pgx.ErrNoRows): // an orphan is told too
		return err
	}
	return n.killedForMemory(ctx, w, row.ID, kill)
}

// taskKilled does the same for the container of a swarm task, which never starts again: Swarm makes another task.
func (n *Nodes) taskKilled(ctx context.Context, w *work, row store.TaskContainer) error {
	kill, about := outOfMemory{nodeNamed: nodeNamed{NodeID: row.NodeID}, Runs: row.State == "running", KilledAt: n.now()}, row.NodeID
	switch s, err := w.GetServiceOfTask(ctx, row.Task); {
	case err == nil:
		kill.ServiceID, kill.ServiceName, kill.Consumer, about = &s.ID, &s.Name, s.Consumer, s.ID
	case !errors.Is(err, pgx.ErrNoRows): // its manager has not told of it yet: all such tasks of a node count as one
		return err
	}
	return n.killedForMemory(ctx, w, about, kill)
}
