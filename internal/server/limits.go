package server

import (
	"sync"

	"golang.org/x/time/rate"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

// Limits bound what callers without a sign-in can make the service do. The public ingress passes on no
// client address, so there is none to count by: it has its own limit for each. What is counted here is
// all joins together, the calls of each node once its signature is checked, and all calls together whose
// signature is refused. So neither a node nor a stranger takes an agent's share. A refused call has cost
// its check by then, which is one read and one signature: what bounds their number is the ingress.
type Limits struct {
	Joins, Refused *rate.Limiter
	PerNode        func() *rate.Limiter // a new one for each node

	mu    sync.Mutex
	nodes map[string]*rate.Limiter // of joined nodes only
}

// NewLimits are the limits of the service. An agent makes about three calls a minute, and a network has
// at most 254 of them.
func NewLimits() *Limits {
	return &Limits{
		Joins:   rate.NewLimiter(5, 20),
		Refused: rate.NewLimiter(50, 300),
		PerNode: func() *rate.Limiter { return rate.NewLimiter(1, 10) },
	}
}

func (l *Limits) join() bool        { return l == nil || l.Joins.Allow() }
func (l *Limits) refusedCall() bool { return l == nil || l.Refused.Allow() }

func (l *Limits) callOf(node string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	limiter, ok := l.nodes[node]
	if !ok {
		limiter = l.PerNode()
		if l.nodes == nil {
			l.nodes = map[string]*rate.Limiter{}
		}
		l.nodes[node] = limiter
	}
	l.mu.Unlock()
	return limiter.Allow()
}

var errRateLimited = &nodes.Refusal{Code: "rate-limited", Message: "too many calls: try again later"}

// later adds when to try again.
func later[A interface{ With(name, value string) A }](answer func(apigen.Problem) A) func(apigen.Problem) A {
	return func(p apigen.Problem) A { return answer(p).With("Retry-After", "5") }
}
