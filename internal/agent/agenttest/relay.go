package agenttest

import (
	"net"
	"net/netip"
	"testing"
)

// NewRelay is a service at an address of a shared network, and the relay in front of it: it is connected to the socket at path until
// the returned function is called. The Host is the service.
func NewRelay(t testing.TB, path string, service netip.Addr) (h *Host, leave func()) {
	t.Helper()
	h = NewHost(t, service)
	return h, h.Relay(t, path)
}

// Relay connects the host to an agent's socket, as another relay after the last one.
func (h *Host) Relay(t testing.TB, path string) (leave func()) {
	t.Helper()
	if h.leave != nil {
		h.leave() // when the last one ends later, it takes the cable out that is plugged in here
	}
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadBuffer(4 << 20)
	h.TUN.Plug()
	ended := make(chan struct{}, 2)
	go func() {
		defer func() { ended <- struct{}{} }()
		buf := make([]byte, 2048)
		for {
			n, err := c.Read(buf)
			if err != nil {
				_ = h.TUN.Close()
				return
			}
			_, _ = h.TUN.Write([][]byte{append([]byte(nil), buf[:n]...)}, 0)
		}
	}()
	go func() {
		defer func() { ended <- struct{}{} }()
		bufs, sizes := [][]byte{make([]byte, 2048)}, []int{0}
		for {
			if _, err := h.TUN.Read(bufs, sizes, 0); err != nil {
				return
			}
			if _, err := c.Write(bufs[0][:sizes[0]]); err != nil {
				return
			}
		}
	}()
	left := false
	leave = func() {
		if !left {
			left = true
			_ = c.Close()
			_ = h.TUN.Close()
			<-ended
			<-ended
		}
	}
	t.Cleanup(leave)
	h.leave = leave
	return leave
}
