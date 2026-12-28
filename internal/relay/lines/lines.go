// Package lines lets the nodes and devices behind one internet address share a rate for what they upload (nodes-47): a big upload of one fills
// the line, and the router there then cuts off the others.
//
// The brake is TCP's own. Whoever relays an upload waits here after each piece it has passed on, reads later, and the sender's window
// closes: nothing is dropped, and whatever program pushes needs to know nothing.
//
// One piece passes at a time. A connection that was quiet goes before the busy ones (see Allowance), so a terminal beside a hundred
// uploads waits for one piece and not for a hundred. The busy ones share by bytes: whoever sends small pieces has its turn more often.
//
// Every byte counts, from the first one of a connection (nodes-57). But nobody waits for the first ones: they are the handshake, or a whole
// small call. The line has to make up for them, see class.first.
//
// The devices of people (nodes-55) have a place of their own in it: while nodes wait, too, these have the larger part, however many connections a
// device opens. A device whose address is not known yet waits at the line with the most nodes, since it may be there.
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

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

const (
	// First is what each connection sends without a wait, however many others there are. It counts all the same, and whoever waits makes up for it.
	First = 16 << 10
	// oneBill is how much of it takes its time at once, and mostFirst the most that is made up for: what 1024 connections, all that there can be,
	// send so at the same time. Without an end many small calls would slow the busy ones down for long after.
	oneBill   = 32 << 10
	mostFirst = 1024 * First
	// Allowance is what a connection may send before the busy ones, and Refill how much of it comes back in each second in which it has
	// nothing to send. While it waits here nothing comes back.
	// All new connections together have the same once more (see class.take), so that one that sends a bit more than First is quick, but
	// hundreds of new uploads are not.
	Allowance = 256 << 10
	Refill    = 128 << 10
	// quickShare to one is how the bytes are divided when both kinds always wait, so that the busy ones never stand still.
	quickShare = 3
	// nodeShare to one is how they are divided between the nodes and the devices of a line.
	nodeShare = 3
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

// Node is one that was heard lately, or a device.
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
	byNode map[netip.Addr]*line // nil for a device that is known to be behind none of the lines
	// strange is the line of the devices that nobody knows an address of; nil without any line.
	strange *line
}

// line is an internet address with a node behind it. It brakes only when somebody else is there, too, and who is strange.
type line struct {
	nodes map[netip.Addr]string
	hosts int // how many of them are no devices

	passing bool // a piece takes its time, until end
	end     time.Time
	timer   *time.Timer
	// own are the pieces of the nodes, and people those of the devices.
	own, people class
	due         int64 // what the nodes may send before the next piece of a device
	waiting     int   // connections that wait now

	// Since the last look at it:
	sent   map[netip.Addr]int64
	waited time.Duration
	most   int
}

// class holds the pieces that wait of the nodes, or of the devices.
type class struct {
	// quick are those of connections that were quiet, busy all others.
	quick, busy queue
	owed        int64 // what quick ones have sent while busy ones waited

	// first is what new connections have sent without a wait and the line has not made up for yet. All of it together is like one quick
	// connection that always has one piece here, the bill, while there is any. Nobody waits for that.
	first  int64
	billed bool
	tag    int64 // of the last bill
	// fresh is what new connections could send before the busy ones at the time freshAt.
	fresh   int64
	freshAt time.Time
}

// charge counts what a new connection has sent without a wait.
func (c *class) charge(bytes int64) {
	c.first = min(mostFirst, c.first+bytes)
	if !c.billed {
		c.bill()
	}
}

// bill puts the next one, if there is anything to make up for.
func (c *class) bill() {
	if c.billed = c.first > 0; c.billed {
		p := &piece{bytes: min(oneBill, c.first)}
		c.first -= p.bytes
		c.tag = c.quick.put(p, c.tag)
	}
}

// take reports whether a new connection may send so much before the busy ones, and counts it then.
func (c *class) take(bytes int64, now time.Time) bool {
	left := min(Allowance, c.fresh+int64(now.Sub(c.freshAt).Seconds()*Refill))
	if bytes > left {
		return false
	}
	c.fresh, c.freshAt = left-bytes, now
	return true
}

// drop lets those go that do not stay; nil is everybody, and then there is nothing to make up for either.
func (c *class) drop(stays func(netip.Addr) bool) {
	c.quick.drop(stays)
	c.busy.drop(stays)
	if stays == nil {
		c.first, c.billed = 0, false
	}
}

func (c *class) empty() bool { return c.quick.Len() == 0 && c.busy.Len() == 0 }

// shared reports whether there is somebody to cut off.
func (n *line) shared() bool { return len(n.nodes) > 1 }

// of is the class of an address.
func (n *line) of(a netip.Addr) *class {
	if wire.Devices.Contains(a) {
		return &n.people
	}
	return &n.own
}

// at is the line that a node or device waits at, nil for none. It has l.mu.
func (l *Limiter) at(a netip.Addr) *line {
	n, known := l.byNode[a]
	if !known && wire.Devices.Contains(a) {
		return l.strange
	}
	return n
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
		if !n.shared() {
			continue
		}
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
	l.lines, l.byNode, l.strange = map[netip.Prefix]*line{}, map[netip.Addr]*line{}, nil
	var strange netip.Prefix
	for p, nodes := range at {
		hosts := 0
		for a := range nodes {
			if wire.Devices.Contains(a) {
				l.byNode[a] = nil
			} else {
				hosts++
			}
		}
		if hosts == 0 {
			continue // devices only: there is no node to cut off
		}
		n := before[p]
		if n == nil {
			n = &line{sent: map[netip.Addr]int64{}}
		}
		n.nodes, n.hosts, l.lines[p] = nodes, hosts, n
		if n.shared() {
			for a := range nodes {
				l.byNode[a] = n
			}
		}
		if s := l.strange; s == nil || hosts > s.hosts || hosts == s.hosts && p.Addr().Less(strange.Addr()) {
			l.strange, strange = n, p
		}
	}
	for p, n := range before {
		if l.lines[p] == n {
			n.release(func(a netip.Addr) bool { return l.at(a) == n })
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
	tag   int64         // its place: the bytes that its connection has had, in the count of the queue
	turn  int64         // of two with the same place the first one goes first
	done  chan struct{} // nil for a bill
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

// drop lets those go that do not stay; nil is everybody.
func (q *queue) drop(stays func(netip.Addr) bool) {
	stay := q.all[:0]
	for _, p := range q.all {
		if stays != nil && (p.done == nil || stays(p.node)) {
			stay = append(stay, p)
		} else if p.done != nil {
			close(p.done)
		}
	}
	clear(q.all[len(stay):])
	q.all = stay
	heap.Init(q)
}

// release lets everybody go on who does not stay; nil is everybody.
func (n *line) release(stays func(netip.Addr) bool) {
	for _, c := range []*class{&n.own, &n.people} {
		c.drop(stays)
	}
	if stays == nil || !n.shared() && n.own.empty() && n.people.empty() {
		n.passing = false
	}
}

// pick is the next piece to pass, nil for none.
func (n *line) pick() *piece {
	if n.people.empty() || n.due > 0 && !n.own.empty() {
		p := n.own.pick()
		if p != nil {
			n.due = max(0, n.due-p.bytes)
		}
		return p
	}
	p := n.people.pick()
	n.due = nodeShare * p.bytes
	return p
}

func (c *class) pick() *piece {
	switch {
	case c.busy.Len() == 0 && c.quick.Len() == 0:
		return nil
	case c.busy.Len() == 0:
		p := c.next()
		c.owed = 0
		return p
	case c.quick.Len() > 0 && c.owed < quickShare*c.busy.all[0].bytes:
		p := c.next()
		c.owed += p.bytes
		return p
	}
	p := c.busy.take()
	c.owed = max(0, c.owed-quickShare*p.bytes)
	return p
}

// next is that of the quick ones. After a bill comes another one.
func (c *class) next() *piece {
	p := c.quick.take()
	if p.done == nil {
		c.bill()
	}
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
		if p.done != nil {
			n.sent[p.node] += p.bytes
			close(p.done)
		}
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

	since       time.Time // when it began, or its last wait was over: since then it had nothing to send
	allowance   int64
	old         bool  // it has sent more than new ones may before the busy ones
	line        *line // the one that the tags are of
	quick, busy int64 // the tags of its last pieces
}

// Flow begins one.
func (l *Limiter) Flow(node netip.Addr) *Flow { return &Flow{l: l, node: node, since: time.Now()} }

// Sent counts a piece that was passed on, and returns when there is room for it on the line: then the next one may be read. Only one goroutine calls it.
func (f *Flow) Sent(bytes int64) {
	if f.l == nil {
		return
	}
	f.sent += bytes
	f.allowance = min(Allowance, f.allowance+int64(time.Since(f.since).Seconds()*Refill))
	f.wait(bytes)
	f.since = time.Now()
}

func (f *Flow) wait(bytes int64) {
	l := f.l
	braked := func() *line {
		if !l.limit.on(time.Now()) {
			return nil
		}
		return l.at(f.node)
	}
	l.mu.Lock()
	n := braked()
	if n != nil && f.sent <= First {
		n.sent[f.node] += bytes
		n.of(f.node).charge(bytes)
		if !n.passing {
			l.pass(n)
		}
		n = nil // nobody waits for these, so the memory does not matter either
	}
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
	c := n.of(f.node)
	done := make(chan struct{})
	p := &piece{node: f.node, bytes: bytes, done: done}
	quick := bytes <= f.allowance
	if quick {
		f.allowance -= bytes
	} else {
		f.old = f.old || f.sent > Allowance || !c.take(bytes, time.Now())
		quick = !f.old
	}
	if quick {
		f.quick = c.quick.put(p, f.quick)
	} else {
		f.busy = c.busy.put(p, f.busy)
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
