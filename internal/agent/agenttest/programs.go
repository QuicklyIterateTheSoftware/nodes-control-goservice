package agenttest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// Host is the kernel of a machine, and its programs.
type Host struct {
	Addr netip.Addr
	Net  *netstack.Net
	TUN  *Cable

	leave func() // ends the relay that this host was last
}

// Cable is a tunnel device that can be plugged into one agent after another, as a kernel's connections outlive an
// agent.
type Cable struct {
	tun.Device
	packets chan []byte
	mu      sync.Mutex
	closed  chan struct{}
}

// NewHost starts one with an address in the nodes' network.
func NewHost(t testing.TB, addr netip.Addr) *Host {
	t.Helper()
	dev, stackNet, err := netstack.CreateNetTUN([]netip.Addr{addr}, nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	// gVisor's loss recovery (RACK) stalls after an outage; the TCP of a real machine is the kernel's.
	f := reflect.ValueOf(stackNet).Elem().FieldByName("stack")
	st := *(**stack.Stack)(unsafe.Pointer(f.UnsafeAddr()))
	off := tcpip.TCPRecovery(0)
	if e := st.SetTransportProtocolOption(tcp.ProtocolNumber, &off); e != nil {
		t.Fatal(e)
	}
	c := &Cable{Device: dev, packets: make(chan []byte, 512)}
	go func() {
		bufs, sizes := [][]byte{make([]byte, 2000)}, []int{0}
		for {
			if _, err := dev.Read(bufs, sizes, 0); err != nil {
				return
			}
			select {
			case c.packets <- append([]byte(nil), bufs[0][:sizes[0]]...):
			case <-t.Context().Done(): // lost: a stack that cannot send holds its locks
			}
		}
	}()
	return &Host{Addr: addr, Net: stackNet, TUN: c}
}

// Plug connects it to an agent.
func (c *Cable) Plug() *Cable {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = make(chan struct{})
	return c
}

// Close pulls the plug.
func (c *Cable) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.closed:
	default:
		close(c.closed)
	}
	return nil
}

// Read is of tun.Device.
func (c *Cable) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	select {
	case p := <-c.packets:
		sizes[0] = copy(bufs[0][offset:], p)
	case <-closed:
		return 0, net.ErrClosed
	}
	for n := 1; n < len(bufs); n++ {
		select {
		case p := <-c.packets:
			sizes[n] = copy(bufs[n][offset:], p)
		default:
			return n, nil
		}
	}
	return len(bufs), nil
}

// BatchSize is of tun.Device.
func (*Cable) BatchSize() int { return 32 }

// Inject sends a packet as the kernel would, whatever is in it.
func (c *Cable) Inject(p []byte) { c.packets <- p }

// Dial opens a TCP connection to a port of another host, and fails when none is there within the time.
func (h *Host) Dial(to *Host, port uint16, within time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	c, err := h.Net.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(to.Addr, port))
	if err == nil {
		err = c.Close()
	}
	return err
}

// Listen accepts and keeps connections.
func (h *Host) Listen(t testing.TB, port uint16) net.Listener {
	t.Helper()
	l, err := h.Net.ListenTCPAddrPort(netip.AddrPortFrom(h.Addr, port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// Ping sends an echo request and waits for its answer.
func (h *Host) Ping(to *Host, within time.Duration) error {
	c, err := h.Net.DialPingAddr(h.Addr, to.Addr)
	if err != nil {
		return err
	}
	defer c.Close()
	end := time.Now().Add(within)
	for n := byte(1); time.Now().Before(end); n++ {
		if _, err := c.Write([]byte{8, 0, 0, 0, 0, 0, 0, n, 'p', 'i', 'n', 'g'}); err != nil {
			return err
		}
		_ = c.SetReadDeadline(time.Now().Add(min(time.Until(end), 300*time.Millisecond)))
		if n, err := c.Read(make([]byte, 100)); err == nil && n > 0 {
			return nil
		}
	}
	return errors.New("no answer")
}

// Stream is a TCP connection with a steady flow. It checks every byte, and measures the longest silence.
type Stream struct {
	mu       sync.Mutex
	last     time.Time
	longest  time.Duration
	received int64
	wrong    bool
	stop     atomic.Bool
	done     chan error
}

const period = 65521

// AsFastAsPossible is for NewStream, instead of a number of bytes.
const AsFastAsPossible = period

var pattern = func() []byte {
	b := make([]byte, period)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	return append(b, b...)
}()

// NewStream connects from to to at the port, and sends n bytes each 5 ms.
func NewStream(t testing.TB, from, to *Host, port uint16, n int) *Stream {
	t.Helper()
	l := to.Listen(t, port)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := from.Net.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(to.Addr, port))
	if err != nil {
		t.Fatalf("%s to %s port %d: %v", from.Addr, to.Addr, port, err)
	}
	r, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	s := &Stream{last: time.Now(), done: make(chan error, 1)}
	go func() {
		for off := 0; !s.stop.Load(); {
			k, err := c.Write(pattern[off : off+n])
			if off = (off + k) % period; err != nil {
				s.done <- err
				return
			}
			if n < period {
				time.Sleep(5 * time.Millisecond)
			}
		}
		_ = c.Close()
	}()
	go func() {
		buf := make([]byte, 32<<10)
		for {
			k, err := r.Read(buf)
			s.mu.Lock()
			off := int(s.received % period)
			s.wrong = s.wrong || !bytes.Equal(buf[:k], pattern[off:off+k])
			s.received += int64(k)
			s.longest, s.last = max(s.longest, time.Since(s.last)), time.Now()
			s.mu.Unlock()
			if err != nil {
				s.done <- nil
				return
			}
		}
	}()
	return s
}

// Mark begins a new measurement.
func (s *Stream) Mark() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.longest, s.last = 0, time.Now()
}

// Pause is the longest silence since Mark.
func (s *Stream) Pause() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(s.longest, time.Since(s.last))
}

// Flows waits until bytes arrive that had not arrived before the call. After an outage the flow comes back only when
// TCP sends again, not when the way is back: its retransmission timer doubles with each try, so the next one can be
// as far away as the outage was long. Here, after 0.2, 0.6, 1.4, 3, 6.2 and 12.6 s.
func (s *Stream) Flows(within time.Duration) error {
	before := s.Received()
	for end := time.Now().Add(within); s.Received() == before; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			return fmt.Errorf("no byte within %s after %d", within, before)
		}
	}
	return nil
}

// Received is how many bytes came.
func (s *Stream) Received() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.received
}

// Ended gets the end of the stream: nil when it was read to its end, or the error of its sender.
func (s *Stream) Ended() <-chan error { return s.done }

// End stops the flow. It returns an error unless every byte arrived.
func (s *Stream) End() error {
	s.stop.Store(true)
	select {
	case err := <-s.done:
		if err == nil && s.wrong {
			err = errors.New("other bytes arrived than were sent")
		}
		return err
	case <-time.After(20 * time.Second):
		return fmt.Errorf("the connection hangs after %d bytes", s.Received())
	}
}

// Beat is a datagram each 10 ms, and measures the longest silence. Nothing sends a lost one again, so this is the
// silence of the path itself, without the time that TCP waits before its next try.
type Beat struct {
	mu      sync.Mutex
	last    time.Time
	longest time.Duration
}

// NewBeat sends from from to the UDP port of to, until the test ends.
func NewBeat(t testing.TB, from, to *Host, port uint16) *Beat {
	t.Helper()
	at := netip.AddrPortFrom(to.Addr, port)
	in, err := to.Net.ListenUDPAddrPort(at)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close() })
	out, err := from.Net.DialUDPAddrPort(netip.AddrPort{}, at)
	if err != nil {
		t.Fatal(err)
	}
	b := &Beat{last: time.Now()}
	var running sync.WaitGroup
	running.Go(func() {
		for t.Context().Err() == nil {
			_, _ = out.Write([]byte("beat")) // one that cannot be sent is silence, too
			time.Sleep(10 * time.Millisecond)
		}
	})
	running.Go(func() {
		buf := make([]byte, 100)
		for {
			if _, err := in.Read(buf); err != nil {
				return
			}
			b.mu.Lock()
			b.longest, b.last = max(b.longest, time.Since(b.last)), time.Now()
			b.mu.Unlock()
		}
	})
	t.Cleanup(func() {
		_, _ = in.Close(), out.Close()
		running.Wait()
	})
	return b
}

// Mark begins a new measurement.
func (b *Beat) Mark() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.longest, b.last = 0, time.Now()
}

// Pause is the longest silence since Mark.
func (b *Beat) Pause() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return max(b.longest, time.Since(b.last))
}
