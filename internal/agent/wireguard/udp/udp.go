// Package udp is WireGuard's UDP socket (a conn.Bind) for small message buffers: it reads and writes
// batches, and never lets the kernel join datagrams, which upstream's Linux bind does and which needs
// a buffer of 64 KiB for each packet (../README.md).
package udp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.zx2c4.com/wireguard/conn"
)

// Batch is how many datagrams one system call takes.
const Batch = 16

// kernelBuffer is what the bind asks the kernel for, each way. The kernel gives at most
// net.core.rmem_max and wmem_max. It counts against the agent's memory limit.
const kernelBuffer = 1 << 20

// Endpoint is a peer's address, and the one of this machine that the peer called.
type Endpoint struct {
	netip.AddrPort
	src     netip.Addr
	cleared atomic.Bool // src is not to be used any more
}

var _ conn.Endpoint = (*Endpoint)(nil)

// ClearSrc lets the kernel choose again. WireGuard calls it when a handshake has no answer.
func (e *Endpoint) ClearSrc() { e.cleared.Store(true) }

// SrcIP is invalid when the kernel chooses.
func (e *Endpoint) SrcIP() netip.Addr {
	if e.cleared.Load() {
		return netip.Addr{}
	}
	return e.src
}

// SrcToString is empty when the kernel chooses.
func (e *Endpoint) SrcToString() string {
	if src := e.SrcIP(); src.IsValid() {
		return src.String()
	}
	return ""
}

func (e *Endpoint) DstToString() string { return e.AddrPort.String() }
func (e *Endpoint) DstIP() netip.Addr   { return e.AddrPort.Addr() }
func (e *Endpoint) DstToBytes() []byte {
	b, _ := e.AddrPort.MarshalBinary()
	return b
}

// batcher is what ipv4.PacketConn and ipv6.PacketConn have in common.
type batcher interface {
	ReadBatch([]ipv4.Message, int) (int, error)
	WriteBatch([]ipv4.Message, int) (int, error)
}

// Bind is the socket pair, one for IPv4 and one for IPv6 where the kernel has it.
type Bind struct {
	mu     sync.RWMutex
	c4, c6 *net.UDPConn
	b4, b6 batcher
	sends  sync.Pool
}

// New makes a closed bind.
func New() *Bind {
	return &Bind{sends: sync.Pool{New: func() any {
		m := make([]ipv4.Message, Batch)
		for i := range m {
			m[i].Buffers = make([][]byte, 1)
		}
		return &m
	}}}
}

var _ conn.Bind = (*Bind)(nil)

// BatchSize is Batch.
func (*Bind) BatchSize() int { return Batch }

// SetMark is not supported and not needed: the agent changes no routing rules.
func (*Bind) SetMark(mark uint32) error {
	if mark != 0 {
		return errors.New("udp: a mark is not supported")
	}
	return nil
}

// ParseEndpoint reads "ip:port".
func (*Bind) ParseEndpoint(s string) (conn.Endpoint, error) {
	a, err := netip.ParseAddrPort(s)
	if err != nil {
		return nil, err
	}
	return &Endpoint{AddrPort: netip.AddrPortFrom(a.Addr().Unmap(), a.Port())}, nil
}

func listen(network string, port int) (*net.UDPConn, error) {
	// Without "do not fragment", as the kernel's WireGuard does it: a line with a small MTU then costs fragments,
	// and not the packet.
	var refused error
	config := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		return errors.Join(raw.Control(func(fd uintptr) {
			if network == "udp4" {
				refused = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MTU_DISCOVER, syscall.IP_PMTUDISC_DONT)
			}
		}), refused)
	}}
	p, err := config.ListenPacket(context.Background(), network, ":"+strconv.Itoa(port))
	if err != nil {
		return nil, err
	}
	c := p.(*net.UDPConn)
	_ = c.SetReadBuffer(kernelBuffer)
	_ = c.SetWriteBuffer(kernelBuffer)
	return c, nil
}

// Open binds the port on every address; 0 picks one.
func (b *Bind) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.c4 != nil || b.c6 != nil {
		return nil, 0, conn.ErrBindAlreadyOpen
	}
	for try := 0; ; try++ {
		c4, err := listen("udp4", int(port))
		if err != nil {
			return nil, 0, err
		}
		bound := c4.LocalAddr().(*net.UDPAddr).Port
		c6, err := listen("udp6", bound)
		if err != nil && !errors.Is(err, syscall.EAFNOSUPPORT) && !errors.Is(err, syscall.EADDRNOTAVAIL) {
			c4.Close()
			if port == 0 && try < 100 && errors.Is(err, syscall.EADDRINUSE) {
				continue
			}
			return nil, 0, err
		}
		b.c4, b.b4 = c4, ipv4.NewPacketConn(c4)
		_ = ipv4.NewPacketConn(c4).SetControlMessage(ipv4.FlagDst, true) // where it is refused, the kernel chooses
		fns := []conn.ReceiveFunc{receive(b.b4, called4)}
		if c6 != nil {
			b.c6, b.b6 = c6, ipv6.NewPacketConn(c6)
			_ = ipv6.NewPacketConn(c6).SetControlMessage(ipv6.FlagDst, true)
			fns = append(fns, receive(b.b6, called6))
		}
		return fns, uint16(bound), nil
	}
}

// called4 and called6 read which address of this machine a datagram was sent to.
func called4(oob []byte) netip.Addr {
	var c ipv4.ControlMessage
	if len(oob) == 0 || c.Parse(oob) != nil {
		return netip.Addr{}
	}
	a, _ := netip.AddrFromSlice(c.Dst)
	return a.Unmap()
}

func called6(oob []byte) netip.Addr {
	var c ipv6.ControlMessage
	if len(oob) == 0 || c.Parse(oob) != nil {
		return netip.Addr{}
	}
	a, _ := netip.AddrFromSlice(c.Dst)
	return a
}

// from is the control message that makes src the sender.
func from(src netip.Addr) []byte {
	switch {
	case src.Is4():
		return (&ipv4.ControlMessage{Src: src.AsSlice()}).Marshal()
	case src.Is6():
		return (&ipv6.ControlMessage{Src: src.AsSlice()}).Marshal()
	}
	return nil
}

// receive reads batches until the socket is closed. WireGuard stops reading for good after an error,
// so any other one is only waited out here.
func receive(from batcher, called func([]byte) netip.Addr) conn.ReceiveFunc {
	messages := make([]ipv4.Message, Batch)
	for i := range messages {
		messages[i].Buffers, messages[i].OOB = make([][]byte, 1), make([]byte, 128)
	}
	return func(bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		m := messages[:min(len(bufs), Batch)]
		for i := range m {
			m[i].Buffers[0], m[i].Addr, m[i].N = bufs[i], nil, 0
		}
		for {
			n, err := from.ReadBatch(m, 0)
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return 0, net.ErrClosed
				}
				time.Sleep(50 * time.Millisecond)
				continue
			}
			for i := range n {
				sizes[i] = 0 // skipped by the caller
				if a, ok := m[i].Addr.(*net.UDPAddr); ok {
					ap := a.AddrPort()
					sizes[i], eps[i] = m[i].N, &Endpoint{AddrPort: netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), src: called(m[i].OOB[:m[i].NN])}
				}
			}
			return n, nil
		}
	}
}

// Send writes the datagrams to one endpoint.
func (b *Bind) Send(bufs [][]byte, endpoint conn.Endpoint) error {
	e, ok := endpoint.(*Endpoint)
	if !ok {
		return conn.ErrWrongEndpointType
	}
	b.mu.RLock()
	to := b.b4
	if e.Addr().Is6() {
		to = b.b6
	}
	closed := b.c4 == nil
	b.mu.RUnlock()
	if to == nil {
		if closed {
			return net.ErrClosed
		}
		return fmt.Errorf("udp: no IPv6 here: %w", syscall.EAFNOSUPPORT)
	}
	addr, src := net.UDPAddrFromAddrPort(e.AddrPort), from(e.SrcIP())
	pooled := b.sends.Get().(*[]ipv4.Message)
	defer func() {
		for i := range *pooled {
			(*pooled)[i].Buffers[0], (*pooled)[i].Addr, (*pooled)[i].OOB = nil, nil, nil
		}
		b.sends.Put(pooled)
	}()
	for len(bufs) > 0 {
		m := (*pooled)[:min(len(bufs), Batch)]
		for i := range m {
			m[i].Buffers[0], m[i].Addr, m[i].OOB = bufs[i], addr, src
		}
		n, err := to.WriteBatch(m, 0)
		if err != nil && src != nil {
			// This machine may have that address no more.
			e.ClearSrc()
			src = nil
			continue
		}
		if err != nil {
			return err
		}
		bufs = bufs[n:]
	}
	return nil
}

// Close closes both sockets; the receive functions then return net.ErrClosed.
func (b *Bind) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	var errs []error
	for _, c := range []*net.UDPConn{b.c4, b.c6} {
		if c != nil {
			errs = append(errs, c.Close())
		}
	}
	b.c4, b.c6, b.b4, b.b6 = nil, nil, nil, nil
	return errors.Join(errs...)
}
