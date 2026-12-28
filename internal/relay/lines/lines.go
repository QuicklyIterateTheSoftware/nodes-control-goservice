// Package lines lets the nodes behind one internet address share a rate for what they upload (nodes-47): a big upload of one node fills
// the line, and the router there then cuts off the others.
//
// The brake is TCP's own. Whoever relays an upload waits here after each piece it has passed on, reads later, and the sender's window
// closes: nothing is dropped, and whatever program pushes needs to know nothing.
package lines

import (
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// Free is what each connection sends without a wait, so that small calls never have one.
	Free = 1 << 20
	// Every is how often the nodes are asked for again, and how often a brake is logged.
	Every = 5 * time.Second
	// felt is the wait of all connections of a line within Every that is worth a line in the log.
	felt = 100 * time.Millisecond
)

// Limit is the rate of each line. The zero value is none.
type Limit struct {
	Mbit int
	// Until is when it ends by itself; zero is not.
	Until time.Time
}

func (l Limit) on(now time.Time) bool { return l.Mbit > 0 && (l.Until.IsZero() || now.Before(l.Until)) }

// Node is one that was heard lately.
type Node struct {
	Name string
	// Addr is its address in the tunnel, At the one its packets come from.
	Addr, At netip.Addr
}

// Limiter holds the lines. A nil one never brakes.
type Limiter struct {
	// Nodes are those heard lately.
	Nodes func() []Node
	// Pressure is true while memory is short. Then nobody waits: what waits is held in memory. nil is never.
	Pressure func() bool
	// Public says whether an address is one of the internet, and so stands for a line; nil is Public.
	Public func(netip.Addr) bool
	Log    *slog.Logger

	mu      sync.Mutex
	limit   Limit
	said    bool          // that the limit is there
	changed chan struct{} // closed when the limit is another one
	lines   map[netip.Prefix]*line
	byNode  map[netip.Addr]*line
}

// line is an internet address with two nodes or more behind it.
type line struct {
	nodes   map[netip.Addr]string
	next    time.Time // when the next piece may pass
	waiting int       // connections that wait now

	// Since the last look at it:
	sent   map[netip.Addr]int64
	waited time.Duration
	most   int
}

// Public reports whether an address is one of the internet. Docker's own say nothing of a line.
func Public(a netip.Addr) bool {
	return a.IsGlobalUnicast() && !a.IsPrivate() && !netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64}), 10).Contains(a)
}

// Limit is the one that is set.
func (l *Limiter) Limit() Limit {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

// Set changes the limit. Whoever waits goes on at once.
func (l *Limiter) Set(limit Limit) {
	l.mu.Lock()
	same := l.limit.Mbit == limit.Mbit && l.limit.Until.Equal(limit.Until)
	if !same {
		l.limit = limit
		if l.changed != nil {
			close(l.changed)
		}
		l.changed = make(chan struct{})
		for _, n := range l.lines {
			n.next = time.Time{}
		}
	}
	l.mu.Unlock()
	if same {
		return
	}
	l.look()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.said = l.limit.on(time.Now()); l.said {
		l.Log.Info("the upload limit is set", "mbit", limit.Mbit, "until", until(limit.Until), "lines", l.text())
	} else {
		l.Log.Info("there is no upload limit")
	}
}

func until(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// text names the lines and the nodes behind each. It has l.mu.
func (l *Limiter) text() string {
	var out []string
	for at, n := range l.lines {
		var names []string
		for _, name := range n.nodes {
			names = append(names, name)
		}
		slices.Sort(names)
		out = append(out, address(at)+": "+strings.Join(names, ", "))
	}
	slices.Sort(out)
	return strings.Join(out, "; ")
}

func address(at netip.Prefix) string {
	if at.IsSingleIP() {
		return at.Addr().String()
	}
	return at.String()
}

// Run follows the nodes, and logs who is braked, until done is closed.
func (l *Limiter) Run(done <-chan struct{}) {
	tick := time.NewTicker(Every)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			l.look()
			l.Report(Every)
		}
	}
}

// look puts the nodes to their lines. A line that stays keeps its queue.
func (l *Limiter) look() {
	nodes, public := l.Nodes(), l.Public
	if public == nil {
		public = Public
	}
	at := map[netip.Prefix]map[netip.Addr]string{}
	for _, n := range nodes {
		a := n.At.Unmap()
		if !a.IsValid() || !public(a) {
			continue
		}
		bits := 32
		if a.Is6() {
			bits = 64 // each machine has an address of its own, the line has the network
		}
		p, _ := a.Prefix(bits)
		if at[p] == nil {
			at[p] = map[netip.Addr]string{}
		}
		at[p][n.Addr] = n.Name
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	before, was := l.lines, l.text()
	l.lines, l.byNode = map[netip.Prefix]*line{}, map[netip.Addr]*line{}
	for p, nodes := range at {
		if len(nodes) < 2 {
			continue // alone: there is nobody to cut off
		}
		n := before[p]
		if n == nil {
			n = &line{sent: map[netip.Addr]int64{}}
		}
		n.nodes, l.lines[p] = nodes, n
		for a := range nodes {
			l.byNode[a] = n
		}
	}
	if now := l.text(); l.said && now != was {
		l.Log.Info("the upload limit counts for other nodes now", "lines", now)
	}
}

// Report logs a record for each line that was braked within the time, and the end of a limit.
func (l *Limiter) Report(within time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.said && !l.limit.on(time.Now()) {
		l.said = false
		l.Log.Info("there is no upload limit", "ended", until(l.limit.Until))
	}
	for at, n := range l.lines {
		var sent int64
		var who []string
		for a, bytes := range n.sent {
			sent += bytes
			name := n.nodes[a]
			if name == "" {
				name = a.String() // it is somewhere else by now
			}
			who = append(who, fmt.Sprintf("%s %.1f", name, float64(bytes)*8/1e6/within.Seconds()))
		}
		if n.waited >= felt {
			slices.Sort(who)
			l.Log.Info("upload limit", "line", address(at), "limitMbit", l.limit.Mbit, "sentMbit", round(float64(sent)*8/1e6/within.Seconds()),
				"nodesMbit", strings.Join(who, ", "), "waitingConnections", n.most, "waitedMs", n.waited.Milliseconds())
		}
		n.sent, n.waited, n.most = map[netip.Addr]int64{}, 0, n.waiting
	}
}

func round(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }

// Flow is what a connection of a node sends.
type Flow struct {
	l    *Limiter
	node netip.Addr
	sent int64
}

// Flow begins one.
func (l *Limiter) Flow(node netip.Addr) *Flow { return &Flow{l: l, node: node} }

// Sent counts a piece that was passed on, and returns when the next one may be read. Only one goroutine calls it.
func (f *Flow) Sent(bytes int64) {
	if f.sent += bytes; f.sent <= Free || f.l == nil {
		return
	}
	l := f.l
	braked := func(now time.Time) *line {
		if !l.limit.on(now) {
			return nil
		}
		return l.byNode[f.node]
	}
	l.mu.Lock()
	n := braked(time.Now())
	l.mu.Unlock()
	if n == nil || l.Pressure != nil && l.Pressure() {
		return
	}
	now := time.Now()
	l.mu.Lock()
	if n = braked(now); n == nil {
		l.mu.Unlock()
		return
	}
	at := n.next
	if at.Before(now) {
		at = now // what was not used is gone: made up for, it would be a burst
	}
	n.next = at.Add(time.Duration(float64(bytes) * 8000 / float64(l.limit.Mbit)))
	n.sent[f.node] += bytes
	until, changed := n.next, l.changed
	if end := l.limit.Until; !end.IsZero() && end.Before(until) {
		until = end
	}
	n.waiting++
	n.most = max(n.most, n.waiting)
	l.mu.Unlock()

	t := time.NewTimer(until.Sub(now))
	select {
	case <-t.C:
	case <-changed:
		t.Stop()
	}
	l.mu.Lock()
	n.waiting--
	n.waited += time.Since(now)
	l.mu.Unlock()
}
