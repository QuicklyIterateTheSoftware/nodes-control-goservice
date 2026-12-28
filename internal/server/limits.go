package server

import (
	"sync"

	"golang.org/x/time/rate"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

// Limits bound what callers without a sign-in can make the service do. The service sees no address: the public ingress
// holds each one to 50 calls a second. What is counted here is the calls of each node once
// its signature is checked, all calls together whose signature or join token is refused, and downloads. So neither a node
// nor a stranger takes an agent's share, and nobody without a good token can keep a machine from joining. A refused
// call has cost its check by then, which is one read and one signature.
type Limits struct {
	// Joins are the refused ones.
	Joins, Refused, Downloads *rate.Limiter
	PerNode                   func() *rate.Limiter // a new one for each node
	PerDocker                 func() *rate.Limiter // the same for its second process, so that neither takes the other's share

	mu    sync.Mutex
	nodes map[string]*rate.Limiter // of joined nodes only, those of the second process behind a prefix
}

// NewLimits are the limits of the service. An agent makes about seven calls a minute: its list, its report
// and its resources every 15 s. Its second process makes more in bursts: up to three
// calls for each change of a container, as it asks for the list again and reports the change and its end, and one a second for the
// inspect documents. A node with several releases has some changes a second, and a refused report would be 5 s late (nodes-68).
// The agent itself sends at most 5 reports a second (internal/agent/containers). A network has at most 254 of them.
func NewLimits() *Limits {
	return &Limits{
		Joins:     rate.NewLimiter(5, 20),
		Refused:   rate.NewLimiter(50, 300),
		Downloads: rate.NewLimiter(1, 10), // of 8 MB each
		PerNode:   func() *rate.Limiter { return rate.NewLimiter(1, 10) },
		PerDocker: func() *rate.Limiter { return rate.NewLimiter(20, 60) },
	}
}

func (l *Limits) refusedJoin() bool { return l == nil || l.Joins.Allow() }
func (l *Limits) download() bool    { return l == nil || l.Downloads.Allow() }
func (l *Limits) refusedCall() bool { return l == nil || l.Refused.Allow() }

func (l *Limits) callOf(node string) bool {
	return l == nil || l.PerNode == nil || l.share(node, l.PerNode)
}

func (l *Limits) dockerCallOf(node string) bool {
	return l == nil || l.PerDocker == nil || l.share("docker "+node, l.PerDocker)
}

func (l *Limits) share(of string, fresh func() *rate.Limiter) bool {
	l.mu.Lock()
	limiter, ok := l.nodes[of]
	if !ok {
		limiter = fresh()
		if l.nodes == nil {
			l.nodes = map[string]*rate.Limiter{}
		}
		l.nodes[of] = limiter
	}
	l.mu.Unlock()
	return limiter.Allow()
}

// later adds when to try again.
func later[A interface{ With(name, value string) A }](answer func(apigen.Problem) A) func(apigen.Problem) A {
	return func(p apigen.Problem) A { return answer(p).With("Retry-After", "5") }
}
