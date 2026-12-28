package mesh

import (
	"net"
	"net/netip"
	"testing"
	"time"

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
