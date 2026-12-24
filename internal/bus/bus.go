// Package bus listens to the events of qits-system.
package bus

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-eventstream-golib"
)

// The consumer ids are storage: never change them.
const (
	DeletedConsumerID = "nodes-control-goservice.target-deleted"
	RenamedConsumerID = "nodes-control-goservice.target-renamed"
)

// The events.
const (
	TargetDeleted = "TargetDeleted"
	TargetRenamed = "TargetRenamed"
)

// Nodes is what the events act on.
type Nodes interface {
	TargetDeleted(ctx context.Context, id string) error
	Poke()
}

// Listeners delete the node of a deleted target, and read the names again after a rename.
func Listeners(nodes Nodes, environment string, log *slog.Logger) []eventstream.Listener {
	ours := func(f eventstream.Frame) bool { return f.Environment == "" || f.Environment == environment }
	return []eventstream.Listener{
		{
			ConsumerID: DeletedConsumerID, Names: []string{TargetDeleted}, Selects: ours, ReplayFromEpoch: true,
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				var e struct {
					TargetID string `json:"targetId"`
				}
				err := f.Decode(&e)
				id, wrong := uuid.Parse(e.TargetID)
				if err != nil || wrong != nil {
					log.WarnContext(ctx, "a TargetDeleted without a target id is settled unhandled", "event", f.ID)
					return nil
				}
				return nodes.TargetDeleted(ctx, id.String())
			},
		},
		{
			// The event only says when to look: the name is the one qits-system has then.
			ConsumerID: RenamedConsumerID, Names: []string{TargetRenamed}, Selects: ours,
			Handle: func(context.Context, pgx.Tx, eventstream.Frame) error {
				nodes.Poke()
				return nil
			},
		},
	}
}
