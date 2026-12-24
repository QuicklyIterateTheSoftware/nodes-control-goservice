// Package bus listens to the events of qits-system, and tells the platform of new suggestions.
package bus

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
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

// DirectConnectionSuggested is published once for each new suggestion.
const DirectConnectionSuggested = "NodeDirectConnectionSuggested"

// suggested is its payload (docs/contract.md).
type suggested struct {
	SuggestionID    string `json:"suggestionId"`
	CallerID        string `json:"callerId"`
	CallerName      string `json:"callerName"`
	CalleeID        string `json:"calleeId"`
	CalleeName      string `json:"calleeName"`
	Address         string `json:"address"`
	Port            int32  `json:"port"`
	RoundTripMicros int32  `json:"roundTripMicros"`
}

// Publisher takes an event; *eventstream.Bus is one.
type Publisher interface {
	Publish(ctx context.Context, e eventstream.Event) (string, error)
}

// Announce publishes a new suggestion. One that cannot be published is in the list all the same.
func Announce(to Publisher, log *slog.Logger) func(context.Context, apigen.Suggestion) {
	return func(ctx context.Context, s apigen.Suggestion) {
		_, err := to.Publish(ctx, eventstream.Event{
			Name: DirectConnectionSuggested, OccurredAt: s.CreatedAt,
			Description: fmt.Sprintf("%s can call %s directly at %s", s.Caller.Target, s.Callee.Target, s.Address),
			Payload: suggested{SuggestionID: s.ID, CallerID: s.Caller.ID, CallerName: s.Caller.Target, CalleeID: s.Callee.ID, CalleeName: s.Callee.Target,
				Address: s.Address, Port: s.Port, RoundTripMicros: s.RoundTripMicros},
		})
		if err != nil {
			log.ErrorContext(ctx, "a new suggestion cannot be announced", "suggestion", s.ID, "error", err)
		}
	}
}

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
