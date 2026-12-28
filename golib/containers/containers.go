// Package containers tells a service at once what changes in its containers on the nodes, and when memory gets free there
// (GET /nodes/api/live of nodes-control, nodes-68).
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
// the nodes that came before the refusal too. Do not compare the wanted limit with FreeMemoryMb: a raise from 2048 to 6000 needs
// 3952, and a node that has them may never have 6000.
package containers

import "time"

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
	// MemoryWaits is why the limit is still larger than MemoryMb. Nil: nothing waits. It is no fault, and Problem has the same text
	// then: the limit goes down once that kills nothing in the container, and InForce tells when. A raise does not wait for it.
	MemoryWaits *Waits `json:"memoryWaits"`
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
}

// Refusal is the body of an answer 409 to a request, a start or a change of memory.
type Refusal struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Node is the id of the only node that can take it, "" for any.
	Node string `json:"node"`
	// FreeMemoryNeededMb is there with CodeNoSpace.
	FreeMemoryNeededMb *int64 `json:"freeMemoryNeededMb"`
}

const (
	// CodeNoSpace: no node has the memory now. Wait until Refusal.MayFit, and make the same call again.
	CodeNoSpace = "no-space"
	// CodeTooLarge: the requests on the node are together too large. That has nothing to do with memory, and no news says when
	// it is over.
	CodeTooLarge = "too-large"
)

// MayFit reports whether the call that was refused for memory can succeed now that a node has so much free. Another one may
// still be faster: then the next refusal has the number to wait for.
//
// Never compare FreeMemoryMb with the wanted limit instead: a raise needs only what is more than the container has already, so
// it would wait for too much, perhaps for ever.
func (r Refusal) MayFit(n Node) bool {
	return r.FreeMemoryNeededMb != nil && n.FreeMemoryMb != nil && (r.Node == "" || r.Node == n.ID) && *n.FreeMemoryMb >= *r.FreeMemoryNeededMb
}
