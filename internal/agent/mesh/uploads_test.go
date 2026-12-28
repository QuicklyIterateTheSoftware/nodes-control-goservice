package mesh

import (
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

// The relay hears of the upload limit, and of the addresses that the nodes behind it come from. Without a limit it hears nothing (nodes-47).
func TestTheRelayHearsOfTheUploadLimit(t *testing.T) {
	t.Parallel()
	w, a, b, g1, _ := home(t, 0)
	g1.share(t)
	a.uses, b.uses = []netip.Prefix{apps}, []netip.Prefix{apps}
	w.start()
	eventually(t, "a and b at g1", 20*time.Second, func() bool { return a.way(g1) == "gateway g1" && b.way(g1) == "gateway g1" })
	dial := func() (*net.UnixConn, chan wire.Uploads) {
		var relay *net.UnixConn
		eventually(t, "the socket", 5*time.Second, func() bool {
			c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: g1.relay, Net: "unixpacket"})
			relay = c
			return err == nil
		})
		heard := make(chan wire.Uploads, 16)
		go func() {
			defer close(heard)
			for buf := make([]byte, wire.MaxUploads); ; {
				n, err := relay.Read(buf)
				if err != nil {
					return
				}
				if u, err := wire.ParseUploads(buf[:n]); err == nil && wire.IsStatus(buf[:n]) {
					heard <- u
				}
			}
		}()
		return relay, heard
	}
	next := func(heard chan wire.Uploads, what string) (u wire.Uploads) {
		t.Helper()
		select {
		case u = <-heard:
		case <-time.After(2 * tellUploads):
			t.Fatalf("the relay does not hear of %s", what)
		}
		return u
	}
	says := func(u wire.Uploads, want control.UploadLimit) {
		t.Helper()
		at := map[netip.Addr]string{}
		for _, n := range u.Nodes {
			at[n.Addr] = n.Name + " " + n.At.String()
		}
		if u.Mbit != want.Mbit || !u.Until.Equal(want.Until) || at[a.Addr] != "a 198.51.100.3" || at[b.Addr] != "b 198.51.100.4" {
			t.Errorf("%+v", u)
		}
	}
	first, heard := dial()
	defer first.Close()
	select {
	case u := <-heard:
		t.Errorf("without a limit: %+v", u)
	case <-time.After(tellUploads + time.Second):
	}
	limit := control.UploadLimit{Mbit: 60, Until: time.Now().Add(time.Hour).UTC().Round(0)}
	g1.shares[0].Uploads = limit
	w.apply()
	says(next(heard, "the limit"), limit)
	another, heardToo := dial()
	defer another.Close()
	says(next(heardToo, "the limit, as the next relay"), limit)
	g1.shares[0].Uploads = control.UploadLimit{}
	w.apply()
	if u := next(heardToo, "the end"); u.Mbit != 0 {
		t.Errorf("no limit any more: %+v", u)
	}
}

// The relay hears where a device comes from, and within two seconds when that is somewhere else: a phone that comes home takes its upload
// along (nodes-55).
func TestTheRelayHearsWhereADeviceIs(t *testing.T) {
	t.Parallel()
	w, a, _, g1, _ := home(t, 0)
	g1.share(t)
	g1.uses, a.uses = []netip.Prefix{apps}, []netip.Prefix{apps}
	g1.shares[0].Uploads = control.UploadLimit{Mbit: 60}
	phone, absent := g1.phone(t, w, 3), g1.phone(t, w, 4)
	// It sleeps, or is somewhere else by now: an address without a session says nothing, and would brake the nodes there.
	g1.clients = []Client{{ID: "device4", At: netip.MustParseAddrPort("198.51.100.104:40000"), Seen: time.Now().Add(-time.Hour)}}
	w.start()
	vip := agenttest.NewHost(t, service)
	var relay *net.UnixConn
	eventually(t, "the socket", 5*time.Second, func() bool {
		c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: g1.relay, Net: "unixpacket"})
		relay = c
		return err == nil
	})
	defer relay.Close()
	var now atomic.Pointer[wire.Uploads]
	go func() {
		for buf := make([]byte, wire.MaxUploads); ; {
			n, err := relay.Read(buf)
			if err != nil {
				return
			}
			if wire.IsStatus(buf[:n]) {
				if u, err := wire.ParseUploads(buf[:n]); err == nil {
					now.Store(&u)
				}
			}
		}
	}()
	from := func(p *agenttest.Phone) string {
		if u := now.Load(); u != nil {
			for _, n := range u.Nodes {
				if n.Addr == p.Addr {
					return n.At.String()
				}
			}
		}
		return ""
	}
	phone.On(t, g1.Key, entrance, "0.0.0.0/0")
	_ = phone.Dial(vip, 443, 100*time.Millisecond) // the first packet makes the session
	eventually(t, "where the device is", 20*time.Second, func() bool { return from(phone) == "198.51.100.103" })
	if at := from(absent); at != "" {
		t.Errorf("a device without a session comes from %s", at)
	}
	phone.Move("192.0.2.77")
	_ = phone.Dial(vip, 443, 100*time.Millisecond)
	eventually(t, "that it is somewhere else", 3*time.Second, func() bool { return from(phone) == "192.0.2.77" })
}
