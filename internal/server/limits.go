package server

import (
	"sync"
	"time"

	"golang.org/x/time/rate"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

// Limits bound what callers without a sign-in can make the service do. The service sees no address: the public ingress
// holds each one to 50 calls a second, and gives a pseudonym for it. What is counted here is the calls of each node once
// its signature is checked, all calls together whose signature or join token is refused, and downloads. So neither a node
// nor a stranger takes an agent's share, and nobody without a good token can keep a machine from joining. A refused
// call has cost its check by then, which is a check and a signature of the answer, and two reads.
//
// The ingress runs 16 calls of this service at once, on the one session that it opens there, and 4 of one address.
// Agents need them too, so only 4 may be downloads, and a slow one is ended (getAgentProgram).
type Limits struct {
	// Joins are the refused ones.
	Joins, Refused, Downloads *rate.Limiter
	PerNode                   func() *rate.Limiter // a new one for each node

	// Of downloads through the public ingress: how many run at once, one for each client, and how often one client may.
	// All together have no rate: that would let 20 clients keep the others from it, and 4 slow ones cost no more.
	PublicDownloads int
	PerClient       func() *rate.Limiter

	mu      sync.Mutex
	nodes   map[string]*rate.Limiter // of joined nodes only
	clients map[string]*rate.Limiter
	running map[string]bool // the clients that download now
	swept   time.Time       // when clients was cleaned last
}

// maxClients bounds the memory: about 200 bytes each.
const maxClients = 10000

// NewLimits are the limits of the service. An agent makes about three calls a minute, and a network has
// at most 254 of them.
func NewLimits() *Limits {
	return &Limits{
		Joins:     rate.NewLimiter(5, 20),
		Refused:   rate.NewLimiter(50, 300),
		Downloads: rate.NewLimiter(1, 10), // of 8 MB each
		PerNode:   func() *rate.Limiter { return rate.NewLimiter(1, 10) },

		PublicDownloads: 4,
		PerClient:       func() *rate.Limiter { return rate.NewLimiter(rate.Every(20*time.Second), 5) },
	}
}

func (l *Limits) refusedJoin() bool { return l == nil || l.Joins.Allow() }
func (l *Limits) download() bool    { return l == nil || l.Downloads.Allow() }
func (l *Limits) refusedCall() bool { return l == nil || l.Refused.Allow() }

// publicDownload lets a client download until done is called, or says no. Clients without a name are one client.
func (l *Limits) publicDownload(client string) (done func(), ok bool) {
	if l == nil {
		return func() {}, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running[client] || len(l.running) >= l.PublicDownloads || !l.ofClient(client).Allow() {
		return nil, false
	}
	if l.running == nil {
		l.running = map[string]bool{}
	}
	l.running[client] = true
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.running, client)
	}, true
}

// ofClient is a client's limiter. The caller holds mu.
func (l *Limits) ofClient(client string) *rate.Limiter {
	if len(l.clients) >= maxClients && l.clients[client] == nil {
		if time.Since(l.swept) > time.Second {
			for name, limiter := range l.clients { // one that is full again says nothing
				if limiter.Tokens() >= float64(limiter.Burst()) {
					delete(l.clients, name)
				}
			}
			l.swept = time.Now()
		}
		if len(l.clients) >= maxClients {
			client = ""
		}
	}
	limiter, ok := l.clients[client]
	if !ok {
		limiter = l.PerClient()
		if l.clients == nil {
			l.clients = map[string]*rate.Limiter{}
		}
		l.clients[client] = limiter
	}
	return limiter
}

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

// later adds when to try again.
func later[A interface{ With(name, value string) A }](answer func(apigen.Problem) A) func(apigen.Problem) A {
	return func(p apigen.Problem) A { return answer(p).With("Retry-After", "5") }
}
