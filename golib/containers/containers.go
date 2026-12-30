// Package containers tells a service at once what changes in its containers on the nodes and in its swarm services, and when
// memory gets free there (GET /nodes/api/live of nodes-control, nodes-68 and nodes-73).
//
//	go containers.Follow(ctx, containers.FollowOptions{
//		Service:   "https://nodes-control.qits." + domain,
//		HTTP:      httpx.NewClient(tokens),
//		Container: func(c containers.Container) { views.put(c); wake(c.ID) },
//		Gone:      func(id string) { views.end(id) },
//		Node:      func(n containers.Node) { retry(func(r containers.Refusal) bool { return r.MayFit(n) }) },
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
//
// # Refused for memory
//
// A 409 with the code no-space is a Refusal. Keep it, and make the same call again once Refusal.MayFit of a Node is true; look at
// the nodes that came before the refusal too. Not every node counts: one without /dev/kvm never takes a container that needs it. MayFit
// knows that, and Refusal.Counts says it. Do not compare the wanted limit with FreeMemoryMb: a raise from 2048 to 6000 needs
// 3952, and a node that has them may never have 6000.
//
// # A deployment
//
// SwarmService tells of the services in the swarms: the state, and in Result what became of the present generation, with the time
// since when the new tasks are healthy and those that failed. Compare Result.Deployment, or Generation, with what was asked for:
// the row before the request can come after its answer. A swarm service is no Service here, which is the address of nodes-control.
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
	PullFailed  bool       `json:"pullFailed"`
	ImageDigest *string    `json:"imageDigest"`
	// MemoryMb is the wanted limit, and MemoryChange the number of its last change.
	MemoryMb     int   `json:"memoryMb"`
	MemoryChange int64 `json:"memoryChange"`
	// MemoryInForce is the limit that Docker holds the container to. Nil: it does not run, or that is not known.
	MemoryInForce *Limit `json:"memoryInForce"`
	// MemoryWaits is why the limit is still larger than MemoryMb. Nil: nothing waits. It is no fault, and Problem has the same text
	// then: the limit goes down once that kills nothing in the container, and InForce tells when. A raise does not wait for it.
	MemoryWaits *Waits `json:"memoryWaits"`
	// StoppedByMaintenance: a maintenance of its node has stopped it, and it starts again by itself when that ends, with the next Generation.
	StoppedByMaintenance bool `json:"stoppedByMaintenance"`
}

// Waits is a lower limit that is not set yet.
type Waits struct {
	CountedMb int    `json:"countedMb"` // the larger limit, which counts for the node until then
	Reason    string `json:"reason"`    // for people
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
	// Maintenance is there while the node is in maintenance: it takes nothing new, and FreeMemoryMb is nil. The row that comes without it says
	// that the node takes work again. Always nil from a nodes-control from before nodes-19.
	Maintenance *Maintenance `json:"maintenance"`
}

// Maintenance is the maintenance of a node that holds now.
type Maintenance struct {
	Since time.Time `json:"since"`
	// Until is when it ends by itself, which somebody can change. Nil: when somebody ends it.
	Until      *time.Time `json:"until"`
	Reason     *string    `json:"reason"`     // for people
	Containers string     `json:"containers"` // keep or stop: what becomes of those that run there
}

// NewContainerMb is the largest new container that a service can get on the node now, a job or a permanent one. service is the
// subject of its token. After no-space, ask again when it is enough on a node that Refusal.Counts. A job that runs can get FreeMemoryMb more instead.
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
	UsedMb     int64  `json:"usedMb"` // the limits of its containers there, and of its swarm services
	// ServicesMb is the part of its swarm services in UsedMb, and ServicesWithoutLimit how many of them have no limit and count as 0. Both are 0 from a
	// nodes-control from before nodes-75, which does not count them.
	ServicesMb           int64 `json:"servicesMb"`
	ServicesWithoutLimit int   `json:"servicesWithoutLimit"`
	// The largest new container of each kind that it can get now. Nil while the node takes none.
	NewPermanentMb *int64 `json:"newPermanentMb"`
	NewJobMb       *int64 `json:"newJobMb"`
	// Waits: it was refused for want of memory below its allotment, and it is its turn.
	Waits bool `json:"waits"`
}

// Refusal is the body of an answer 409 to a request, a start or a change of memory.
type Refusal struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Node is the id of the only node that can take it, or the first of Nodes, "" for any.
	Node string `json:"node"`
	// Nodes are the ids of those that can take it, when that are several and not all: the others have no /dev/kvm, or an agent that is
	// too old for the request. Use Counts.
	Nodes []string `json:"nodes"`
	// FreeMemoryNeededMb is there with CodeNoSpace, unless the allotment of the service or the turn of another one is the reason.
	// No free memory helps then: ask again when Node.NewContainerMb is enough on a node that Counts, and after two minutes to keep a turn.
	FreeMemoryNeededMb *int64 `json:"freeMemoryNeededMb"`
	// Maintenance is there with CodeNoSpace when the maintenance of these nodes is a reason, the first to end first. There is nothing else to
	// do than without it: such a node has no FreeMemoryMb until its maintenance ends, so MayFit says when. It is there to tell people, and to know
	// that it takes long.
	Maintenance []NodeInMaintenance `json:"maintenance"`
}

// NodeInMaintenance is a node that can take what was refused once its maintenance has ended.
type NodeInMaintenance struct {
	Node   NodeRef    `json:"node"`
	Until  *time.Time `json:"until"`  // when it ends by itself. Nil: when somebody ends it
	Reason *string    `json:"reason"` // for people
}

const (
	// CodeNoSpace: no node has the memory now. Wait until Refusal.MayFit, and make the same call again. Without FreeMemoryNeededMb it never
	// says so: see there.
	CodeNoSpace = "no-space"
	// CodeTooLarge: the requests on the node are together too large. That has nothing to do with memory, and no news says when
	// it is over.
	CodeTooLarge = "too-large"
)

// Counts reports whether the node can take what was refused at all. What is free on another one means nothing.
func (r Refusal) Counts(n Node) bool {
	if len(r.Nodes) > 0 {
		return slices.Contains(r.Nodes, n.ID)
	}
	return r.Node == "" || r.Node == n.ID
}

// MayFit reports whether the call that was refused for memory can succeed now that a node has so much free. Another one may
// still be faster: then the next refusal has the number to wait for.
//
// Never compare FreeMemoryMb with the wanted limit instead: a raise needs only what is more than the container has already, so
// it would wait for too much, perhaps for ever.
func (r Refusal) MayFit(n Node) bool {
	return r.FreeMemoryNeededMb != nil && n.FreeMemoryMb != nil && r.Counts(n) && *n.FreeMemoryMb >= *r.FreeMemoryNeededMb
}
