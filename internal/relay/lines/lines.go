// Package lines lets the nodes behind one internet address share a rate for what they upload (nodes-47): a big upload of one node fills
// the line, and the router there then cuts off the others.
//
// The brake is TCP's own. Whoever relays an upload waits here after each piece it has passed on, reads later, and the sender's window
// closes: nothing is dropped, and whatever program pushes needs to know nothing.
//
// One piece passes at a time. A connection that was quiet goes before the busy ones (see Allowance), so a terminal beside a hundred
// uploads waits for one piece and not for a hundred. The busy ones share by bytes: whoever sends small pieces has its turn more often.
package lines

import (
	"container/heap"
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
	// Allowance is what a connection may send before the busy ones, and Refill how much of it comes back in each second in which it has
	// nothing to send. While it waits here nothing comes back.
	Allowance = 256 << 10
	Refill    = 128 << 10
	// quickShare to one is how the bytes are divided when both kinds always wait, so that the busy ones never stand still.
	quickShare = 3
	// Every is how often a brake is logged, and glance how often the nodes are asked for again.
	Every  = 5 * time.Second
	glance = time.Second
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

	mu     sync.Mutex
	limit  Limit
	said   bool // that the limit is there
	lines  map[netip.Prefix]*line
	byNode map[netip.Addr]*line
}

// line is an internet address with two nodes or more behind it.
type line struct {
	nodes map[netip.Addr]string

	passing bool // a piece takes its time, until end
	end     time.Time
	timer   *time.Timer
	// quick are the pieces of connections that were quiet, busy all others.
	quick, busy queue
	owed        int64 // what quick ones have sent while busy ones waited
	waiting     int   // connections that wait now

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

// Set changes the limit, and looks at the nodes. Whoever waits under another limit goes on at once.
func (l *Limiter) Set(limit Limit) {
	l.mu.Lock()
	same := l.limit.Mbit == limit.Mbit && l.limit.Until.Equal(limit.Until)
	if !same {
		l.limit = limit
		for _, n := range l.lines {
			n.release(nil)
		}
	}
	l.mu.Unlock()
	l.look()
	if same {
		return
	}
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
	look, report := time.NewTicker(glance), time.NewTicker(Every)
	defer look.Stop()
	defer report.Stop()
	for {
		select {
		case <-done:
			l.mu.Lock()
			l.limit = Limit{}
			for _, n := range l.lines {
				n.release(nil)
				if n.timer != nil {
					n.timer.Stop()
				}
			}
			l.mu.Unlock()
			return
		case <-look.C:
			l.look()
		case <-report.C:
			l.Report(Every)
		}
	}
}

// look puts the nodes to their lines. A line that stays keeps its queue; who is on another one now, or alone, waits no longer.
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
	for p, n := range before {
		if l.lines[p] == n {
			n.release(n.nodes)
		} else {
			n.release(nil)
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

// piece is what a connection has passed on, and waits for.
type piece struct {
	node  netip.Addr
	bytes int64
	tag   int64 // its place: the bytes that its connection has had, in the count of the queue
	turn  int64 // of two with the same place the first one goes first
	done  chan struct{}
}

// queue holds pieces so that each connection gets the same number of bytes (self-clocked fair queueing).
type queue struct {
	all  []*piece
	tag  int64 // of the last one that left
	turn int64
}

func (q *queue) Len() int      { return len(q.all) }
func (q *queue) Swap(i, j int) { q.all[i], q.all[j] = q.all[j], q.all[i] }
func (q *queue) Push(p any)    { q.all = append(q.all, p.(*piece)) }
func (q *queue) Less(i, j int) bool {
	a, b := q.all[i], q.all[j]
	return a.tag < b.tag || a.tag == b.tag && a.turn < b.turn
}

func (q *queue) Pop() any {
	last := len(q.all) - 1
	p := q.all[last]
	q.all[last] = nil
	q.all = q.all[:last]
	return p
}

// put adds a piece of a connection whose last one had the tag before.
func (q *queue) put(p *piece, before int64) (tag int64) {
	q.turn++
	p.tag, p.turn = max(q.tag, before)+p.bytes, q.turn
	heap.Push(q, p)
	return p.tag
}

func (q *queue) take() *piece {
	p := heap.Pop(q).(*piece)
	q.tag = p.tag
	return p
}

// drop lets those go whose node is not among the nodes.
func (q *queue) drop(nodes map[netip.Addr]string) {
	stay := q.all[:0]
	for _, p := range q.all {
		if _, ok := nodes[p.node]; ok {
			stay = append(stay, p)
		} else {
			close(p.done)
		}
	}
	clear(q.all[len(stay):])
	q.all = stay
	heap.Init(q)
}

// release lets everybody go on whose node is not among the nodes; nil is everybody.
func (n *line) release(nodes map[netip.Addr]string) {
	n.quick.drop(nodes)
	n.busy.drop(nodes)
	if nodes == nil {
		n.passing = false
	}
}

// pick is the next piece to pass, nil for none.
func (n *line) pick() *piece {
	switch {
	case n.busy.Len() == 0 && n.quick.Len() == 0:
		return nil
	case n.busy.Len() == 0:
		n.owed = 0
		return n.quick.take()
	case n.quick.Len() > 0 && n.owed < quickShare*n.busy.all[0].bytes:
		p := n.quick.take()
		n.owed += p.bytes
		return p
	}
	p := n.busy.take()
	n.owed = max(0, n.owed-quickShare*p.bytes)
	return p
}

// pass begins the next piece when the time of the last one is over. Its connection goes on at the beginning: so the next piece of that one is
// here in time, and it can have two turns in a row. It has l.mu.
func (l *Limiter) pass(n *line) {
	now := time.Now()
	if !l.limit.on(now) {
		n.release(nil)
		return
	}
	for !n.passing || !now.Before(n.end) {
		start := now // what was not used is gone: made up for, it would be a burst
		if n.passing {
			start = n.end // the timer is late, the next piece is not
		}
		p := n.pick()
		if n.passing = p != nil; p == nil {
			return
		}
		n.end = start.Add(time.Duration(float64(p.bytes) * 8000 / float64(l.limit.Mbit)))
		n.sent[p.node] += p.bytes
		close(p.done)
	}
	next := n.end
	if end := l.limit.Until; !end.IsZero() && end.Before(next) {
		next = end
	}
	if n.timer == nil {
		n.timer = time.AfterFunc(next.Sub(now), func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if n.passing {
				l.pass(n)
			}
		})
	} else {
		n.timer.Reset(next.Sub(now))
	}
}

// Flow is what a connection of a node sends.
type Flow struct {
	l    *Limiter
	node netip.Addr
	sent int64

	since       time.Time // when its last wait was over: since then it had nothing to send
	allowance   int64
	line        *line // the one that the tags are of
	quick, busy int64 // the tags of its last pieces
}

// Flow begins one.
func (l *Limiter) Flow(node netip.Addr) *Flow { return &Flow{l: l, node: node} }

// Sent counts a piece that was passed on, and returns when there is room for it on the line: then the next one may be read. Only one goroutine calls it.
func (f *Flow) Sent(bytes int64) {
	if f.l == nil {
		return
	}
	if f.sent += bytes; f.sent > Free {
		f.allowance = min(Allowance, f.allowance+int64(time.Since(f.since).Seconds()*Refill))
		f.wait(bytes)
	}
	f.since = time.Now()
}

func (f *Flow) wait(bytes int64) {
	l := f.l
	braked := func() *line {
		if !l.limit.on(time.Now()) {
			return nil
		}
		return l.byNode[f.node]
	}
	l.mu.Lock()
	n := braked()
	l.mu.Unlock()
	if n == nil || l.Pressure != nil && l.Pressure() {
		return
	}
	l.mu.Lock()
	if n = braked(); n == nil {
		l.mu.Unlock()
		return
	}
	if f.line != n {
		f.line, f.quick, f.busy = n, 0, 0
	}
	done := make(chan struct{})
	p := &piece{node: f.node, bytes: bytes, done: done}
	if bytes <= f.allowance {
		f.allowance -= bytes
		f.quick = n.quick.put(p, f.quick)
	} else {
		f.busy = n.busy.put(p, f.busy)
	}
	n.waiting++
	n.most = max(n.most, n.waiting)
	if !n.passing {
		l.pass(n)
	}
	l.mu.Unlock()

	began := time.Now()
	<-done
	l.mu.Lock()
	n.waiting--
	n.waited += time.Since(began)
	l.mu.Unlock()
}
