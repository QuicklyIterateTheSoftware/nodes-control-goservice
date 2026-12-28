package agent

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// Every agent passes calls of other nodes on to the control service, so that a node without a way of its own to the
// private network gets there through any node that has one. It copies bytes and nothing else: the TLS goes from the node
// that calls to the control service, and it goes nowhere but to the control service's own address, never to another node.
const (
	// The memory: a connection has two buffers here and four in the kernel, about 300 KiB, so all together have less
	// than 5 MiB. That is part of what mesh.Divide leaves beside the packets.
	maxForwards     = 16
	forwardsPerNode = 2
	forwardBuffer   = 16 << 10
	forwardSocket   = 32 << 10 // the kernel takes twice that
	// forwardIdle is longer than an agent waits for a change.
	forwardIdle = 3 * time.Minute
	// forwardDial is shorter than the caller's patience with all ways.
	forwardDial = 8 * time.Second
)

// notForOthers are addresses that no call of another node is passed on to, whatever the DNS of this machine says: those
// of the nodes, and those that mean this machine or its link.
func notForOthers(a netip.Addr) bool {
	a = a.Unmap()
	return control.Inside(a) || a.IsLoopback() || a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsMulticast()
}

type forward struct {
	// straight connects to the control service, member says whether an address is a node's.
	straight func(ctx context.Context) (net.Conn, error)
	member   func(netip.Addr) bool
	idle     time.Duration

	mu   sync.Mutex
	open map[netip.Addr]int
	all  int
}

// serve passes calls on until ctx ends, and closes ln and all connections then.
func (f *forward) serve(ctx context.Context, ln net.Listener) {
	defer context.AfterFunc(ctx, func() { _ = ln.Close() })()
	var running sync.WaitGroup
	defer running.Wait()
	for {
		c, err := ln.Accept()
		if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
			if err == nil {
				_ = c.Close()
			}
			return
		}
		if err != nil { // no file left, for example
			if !wait(ctx, time.Second) {
				return
			}
			continue
		}
		from, err := netip.ParseAddrPort(c.RemoteAddr().String())
		node := from.Addr().Unmap()
		if err != nil || !f.member(node) || !f.take(node) {
			_ = c.Close()
			continue
		}
		running.Go(func() {
			defer f.give(node)
			f.pass(ctx, c)
		})
	}
}

func (f *forward) take(node netip.Addr) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.all >= maxForwards || f.open[node] >= forwardsPerNode {
		return false
	}
	if f.open == nil {
		f.open = map[netip.Addr]int{}
	}
	f.all++
	f.open[node]++
	return true
}

func (f *forward) give(node netip.Addr) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.all--
	if f.open[node]--; f.open[node] == 0 {
		delete(f.open, node)
	}
}

// pass copies both ways until one side ends, or nothing has come for a while.
func (f *forward) pass(ctx context.Context, a net.Conn) {
	defer a.Close()
	small(a)
	dialling, cancel := context.WithTimeout(ctx, forwardDial)
	b, err := f.straight(dialling)
	cancel()
	if err != nil {
		return
	}
	small(b)
	copyBoth(ctx, a, b, f.idle)
}

// copyBoth copies between the two until one side ends, nothing has come for a while, or ctx ends. It closes both.
func copyBoth(ctx context.Context, a, b net.Conn, idle time.Duration) {
	both := func() { _, _ = a.Close(), b.Close() }
	defer both()
	defer context.AfterFunc(ctx, both)()
	touch := func() {
		until := time.Now().Add(idle)
		_, _ = a.SetDeadline(until), b.SetDeadline(until)
	}
	touch()
	var other sync.WaitGroup
	other.Go(func() { defer both(); copyAll(a, b, touch) })
	copyAll(b, a, touch)
	both()
	other.Wait()
}

func copyAll(to, from net.Conn, touch func()) {
	buf := make([]byte, forwardBuffer)
	for {
		n, err := from.Read(buf)
		if n > 0 {
			touch()
			if _, err := to.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// small bounds what the kernel holds for a connection.
func small(c net.Conn) { holds(c, forwardSocket) }

func holds(c net.Conn, bytes int) {
	if s, ok := c.(interface {
		SetReadBuffer(int) error
		SetWriteBuffer(int) error
	}); ok {
		_, _ = s.SetReadBuffer(bytes), s.SetWriteBuffer(bytes)
	}
}
