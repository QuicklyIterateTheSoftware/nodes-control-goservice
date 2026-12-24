package server

import (
	"sync"

	"golang.org/x/time/rate"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

// Limits bound what callers without a sign-in can make the service do. The public ingress passes on no
// client address, so there is none to count by: it has its own limit for each. What is counted here is
// all calls together, and those of each node once its signature is checked, so that no node takes the
// others' share.
type Limits struct {
	joins, calls *rate.Limiter
	perNode      func() *rate.Limiter

	mu    sync.Mutex
	nodes map[string]*rate.Limiter // of joined nodes only
}

// NewLimits are the limits of the service. An agent makes about three calls a minute, and a network has
// at most 254 of them.
func NewLimits() *Limits {
	return &Limits{
		joins:   rate.NewLimiter(5, 20),
		calls:   rate.NewLimiter(50, 300),
		perNode: func() *rate.Limiter { return rate.NewLimiter(1, 10) },
		nodes:   map[string]*rate.Limiter{},
	}
}

func (l *Limits) join() bool { return l == nil || l.joins.Allow() }
func (l *Limits) call() bool { return l == nil || l.calls.Allow() }

func (l *Limits) callOf(node string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	limiter, ok := l.nodes[node]
	if !ok {
		limiter = l.perNode()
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
