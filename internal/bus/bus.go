// Package bus listens to the events of qits-system, and tells the platform of changed nodes and new suggestions.
package bus

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-eventstream-golib"
)

// The consumer ids are storage: never change them.
const (
	DeletedConsumerID = "nodes-control-goservice.target-deleted"
	RenamedConsumerID = "nodes-control-goservice.target-renamed"
	UserConsumerID    = "nodes-control-goservice.user-deleted"
)

// The events.
const (
	TargetDeleted = "TargetDeleted"
	TargetRenamed = "TargetRenamed"
	UserDeleted   = "UserDeleted"
)

// DirectConnectionSuggested is published for a new suggestion.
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

// How long qits-events keeps each event that is published here: 30 days, as nobody replays them from the start of
// the log.
var keep = map[string]eventstream.Keep{
	NodesChanged:                 eventstream.KeepDays(30),
	DirectConnectionSuggested:    eventstream.KeepDays(30),
	DeviceRemoved:                eventstream.KeepDays(30),
	nodes.NodeLost:               eventstream.KeepDays(30),
	nodes.NodeBack:               eventstream.KeepDays(30),
	nodes.NodeMaintenanceStarted: eventstream.KeepDays(30),
	nodes.NodeMaintenanceEnded:   eventstream.KeepDays(30),
	nodes.NodeOomKilled:          eventstream.KeepDays(30),
}

// publish sends e with how long it is kept. A name that is not in keep is not published.
func publish(ctx context.Context, to Publisher, e eventstream.Event) error {
	k, ok := keep[e.Name]
	if !ok {
		return fmt.Errorf("it is not said how long %q is kept", e.Name)
	}
	e.Keep = k
	_, err := to.Publish(ctx, e)
	return err
}

// Announce publishes a new suggestion. One that cannot be published is in the list all the same.
func Announce(to Publisher, log *slog.Logger) func(context.Context, apigen.Suggestion) {
	return func(ctx context.Context, s apigen.Suggestion) {
		err := publish(ctx, to, eventstream.Event{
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

// NodesChanged is published when somebody who shows the nodes has to read them again.
const NodesChanged = "NodesChanged"

// changed is its payload (docs/contract.md). It has no names and no addresses.
type changed struct {
	Nodes []changedNode `json:"nodes"`
}

type changedNode struct {
	NodeID  string   `json:"nodeId"`
	Changes []string `json:"changes"`
}

// Changed publishes which nodes have changed.
func Changed(to Publisher, log *slog.Logger) func(context.Context, []nodes.Changes) {
	return func(ctx context.Context, all []nodes.Changes) {
		payload := changed{Nodes: make([]changedNode, 0, len(all))}
		for _, c := range all {
			payload.Nodes = append(payload.Nodes, changedNode{NodeID: c.Node, Changes: c.What})
		}
		if err := publish(ctx, to, eventstream.Event{Name: NodesChanged, Description: fmt.Sprintf("changed nodes: %d", len(all)), Payload: payload}); err != nil {
			log.ErrorContext(ctx, "changes of nodes cannot be told", "nodes", len(all), "error", err)
		}
	}
}

// DeviceRemoved is published for each removed device.
const DeviceRemoved = "DeviceRemoved"

// removed is its payload (docs/contract.md).
type removed struct {
	DeviceID  string `json:"deviceId"`
	Owner     string `json:"owner"`
	Name      string `json:"name"`
	PublicKey string `json:"publicKey"`
	Address   string `json:"address"`
	Reason    string `json:"reason"`
}

// Removed publishes the end of a device. The caller tries again after an error.
func Removed(to Publisher) func(context.Context, apigen.Device) error {
	return func(ctx context.Context, d apigen.Device) error {
		return publish(ctx, to, eventstream.Event{
			Name: DeviceRemoved, OccurredAt: *d.RemovedAt, Description: fmt.Sprintf("the device %s is removed", d.Name),
			Payload: removed{DeviceID: d.ID, Owner: d.Owner, Name: d.Name, PublicKey: d.PublicKey, Address: d.Address, Reason: d.RemovedReason.String()},
		})
	}
}

// Happened publishes what happened to a node. The caller tries again after an error, with the same id.
func Happened(to Publisher) func(context.Context, nodes.Happening) error {
	return func(ctx context.Context, h nodes.Happening) error {
		return publish(ctx, to, eventstream.Event{ID: h.ID, Name: h.Name, OccurredAt: h.OccurredAt, Description: h.Description, Payload: h.Payload})
	}
}

// Nodes is what the events act on.
type Nodes interface {
	TargetDeleted(ctx context.Context, id string) error
	Poke()
	UserDeleted(ctx context.Context, id string) error
}

// Listeners delete the node of a deleted target, read the names again after a rename, and remove the devices of a deleted person.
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
		{
			ConsumerID: UserConsumerID, Names: []string{UserDeleted}, Selects: ours, ReplayFromEpoch: true,
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				var e struct {
					UserID string `json:"userId"`
				}
				err := f.Decode(&e)
				id, wrong := uuid.Parse(e.UserID)
				if err != nil || wrong != nil {
					log.WarnContext(ctx, "a UserDeleted without a user id is settled unhandled", "event", f.ID)
					return nil
				}
				return nodes.UserDeleted(ctx, id.String())
			},
		},
	}
}
