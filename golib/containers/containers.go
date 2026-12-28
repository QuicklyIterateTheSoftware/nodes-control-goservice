// Package containers tells a service at once what changes in its containers on the nodes, and when memory gets free there
// (GET /nodes/api/live of nodes-control, nodes-68).
//
//	go containers.Follow(ctx, containers.FollowOptions{
//		Service:   "https://nodes-control.qits." + domain,
//		HTTP:      httpx.NewClient(tokens),
//		Container: func(c containers.Container) { views.put(c); wake(c.ID) },
//		Gone:      func(id string) { views.end(id) },
//		Node:      func(n containers.Node) { queue.mayFit(n.ID, n.FreeMemoryMb) },
//		Ready:     func() { wakeAll() },
//		Lost:      func(error) { pollMeanwhile() },
//	})
//
// # A change of memory
//
// The answer of PUT /nodes/api/containers/{id}/memory has the number of the change, memoryChange. The new limit is in force
// once Container.InForce of that number is true. Never compare the megabytes instead: after 6000, 128 and 6000 the first and
// the last are the same.
//
// A node whose agent is from before nodes-68 never says which limit is in force: MemoryInForce stays nil while the container
// runs, for as long as that agent is there. Agents are updated a few minutes after nodes-control.
package containers

import (
	"slices"
	"time"
)

// KeepTurn is how often to ask again for a container that was refused with no-space, also when the stream says nothing. A
// service that does not ask for 3 minutes loses its turn, where services have allotments (section 14.11 of the contract).
const KeepTurn = 2 * time.Minute

// The states of a container. There can be more: treat an unknown one as one that does not run yet.
const (
	StateWaiting    = "waiting" // its node has not said anything of this generation yet
	StatePulling    = "pulling"
	StateStarting   = "starting"
	StateRunning    = "running"
	StateRestarting = "restarting"
	StateStopping   = "stopping"
	StateStopped    = "stopped"
	StateExited     = "exited"
	StateFailed     = "failed" // Problem says why; it is not tried again
	StateGone       = "gone"   // somebody removed it on the node
	StateEnding     = "ending" // it was given up
	StateNodeAway   = "node-away"
)

// Container is one as the stream has it. GET /nodes/api/containers/{id} has the rest.
type Container struct {
	ID        string  `json:"id"`
	Consumer  string  `json:"consumer"`
	Reference *string `json:"reference"`
	Node      NodeRef `json:"node"`
	// Generation rises with each request that makes a new container in the place of the old one, and with each start. What
	// follows from State to ImageDigest is of this one.
	Generation  int64      `json:"generation"`
	Wanted      string     `json:"wanted"` // running, stopped or ended
	State       string     `json:"state"`
	LastState   *string    `json:"lastState"` // with StateNodeAway: the one before
	StateSince  time.Time  `json:"stateSince"`
	StartedAt   *time.Time `json:"startedAt"`
	FinishedAt  *time.Time `json:"finishedAt"`
	ExitCode    *int       `json:"exitCode"`
	OutOfMemory bool       `json:"outOfMemory"`
	Health      string     `json:"health"` // none, starting, healthy or unhealthy
	Problem     *string    `json:"problem"`
	ImageDigest *string    `json:"imageDigest"`
	// MemoryMb is the wanted limit, and MemoryChange the number of its last change.
	MemoryMb     int   `json:"memoryMb"`
	MemoryChange int64 `json:"memoryChange"`
	// MemoryInForce is the limit that Docker holds the container to. Nil: it does not run, or that is not known.
	MemoryInForce *Limit `json:"memoryInForce"`
}

// InForce reports whether the change of memory with this number is in force, or a later one.
func (c Container) InForce(change int64) bool {
	return c.MemoryInForce != nil && c.MemoryInForce.Change != nil && *c.MemoryInForce.Change >= change
}

// NodeRef names a node.
type NodeRef struct {
	ID     string `json:"id"`
	Target string `json:"target"` // its name in qits-system
}

// Limit is a memory limit that Docker has confirmed.
type Limit struct {
	MemoryMb int `json:"memoryMb"`
	// Change is the MemoryChange that it belongs to. Nil: not known which.
	Change *int64 `json:"change"`
}

// Node is what a new container can have on a node now. Nothing is kept for anybody: somebody else may be faster.
type Node struct {
	ID     string `json:"id"`
	Target string `json:"target"`
	// FreeMemoryMb is nil while the node takes no container, as when it is away.
	FreeMemoryMb *int64 `json:"freeMemoryMb"`
	// AllotmentsApply: the allotments of the node decide what a service gets there. False too from a nodes-control from before
	// nodes-65.
	AllotmentsApply bool            `json:"allotmentsApply"`
	Services        []ServiceMemory `json:"services"`
}

// NewContainerMb is the largest new container that a service can get on the node now, a job or a permanent one. service is the
// subject of its token. After no-space, ask again when it is enough. A job that runs can get FreeMemoryMb more instead.
func (n Node) NewContainerMb(service string, job bool) int64 {
	if n.FreeMemoryMb == nil {
		return 0
	}
	if !n.AllotmentsApply {
		return *n.FreeMemoryMb
	}
	at := slices.IndexFunc(n.Services, func(s ServiceMemory) bool { return s.Service == service })
	if at < 0 {
		return 0
	}
	mb := n.Services[at].NewPermanentMb
	if job {
		mb = n.Services[at].NewJobMb
	}
	if mb == nil {
		return 0
	}
	return *mb
}

// ServiceMemory is what one service has of the memory of a node, in MiB. GET /nodes/api/allotments has the same rows.
type ServiceMemory struct {
	Node    NodeRef `json:"node"`
	Service string  `json:"service"` // the subject of its token
	Applies bool    `json:"applies"`
	// Percent is its allotment, of the usable memory of the node. Nil: it has none.
	Percent    *int   `json:"percent"`
	AllottedMb *int64 `json:"allottedMb"`
	UsedMb     int64  `json:"usedMb"` // the limits of its containers there
	// The largest new container of each kind that it can get now. Nil while the node takes none.
	NewPermanentMb *int64 `json:"newPermanentMb"`
	NewJobMb       *int64 `json:"newJobMb"`
	// Waits: it was refused for want of memory below its allotment, and it is its turn.
	Waits bool `json:"waits"`
}
