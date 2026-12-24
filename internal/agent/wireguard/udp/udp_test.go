package udp

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
)

// A machine with several addresses answers from the one that was called: a NAT in between knows no other.
func TestTheAnswerComesFromTheAddressThatWasCalled(t *testing.T) {
	b := New()
	fns, port, err := b.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	c, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: int(port)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("question"))
	bufs, sizes, eps := [][]byte{make([]byte, 2048)}, make([]int, 1), make([]conn.Endpoint, 1)
	if n, err := fns[0](bufs, sizes, eps); n != 1 || err != nil || string(bufs[0][:sizes[0]]) != "question" {
		t.Fatalf("%d %v", n, err)
	}
	hear := func(want string) {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		got := make([]byte, 100)
		if n, err := c.Read(got); err != nil || string(got[:n]) != want { // a connected socket takes it from 127.0.0.2 only
			t.Errorf("%q %v", got[:n], err)
		}
	}
	if err := b.Send([][]byte{[]byte("answer"), []byte("two")}, eps[0]); err != nil {
		t.Fatal(err)
	}
	hear("answer")
	hear("two")
	if eps[0].DstIP() != netip.MustParseAddr("127.0.0.1") || eps[0].SrcToString() != "127.0.0.2" {
		t.Errorf("from %s to %s", eps[0].DstToString(), eps[0].SrcToString())
	}
}

// An address that this machine has no more is no reason to be silent.
func TestAnAddressThatIsGoneIsForgotten(t *testing.T) {
	b := New()
	if _, _, err := b.Open(0); err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	to := &Endpoint{AddrPort: c.LocalAddr().(*net.UDPAddr).AddrPort(), src: netip.MustParseAddr("203.0.113.77")}
	for range 2 {
		if err := b.Send([][]byte{[]byte("hello")}, to); err != nil {
			t.Error(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if n, _, err := c.ReadFromUDP(make([]byte, 100)); n != 5 {
			t.Error(err)
		}
	}
	if to.SrcToString() != "" {
		t.Error("it is kept")
	}
}
