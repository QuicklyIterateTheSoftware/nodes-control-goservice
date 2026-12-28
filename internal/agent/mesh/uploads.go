package mesh

import (
	"net"
	"net/netip"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

// tellUploads is how often is looked whether the relay needs to know something else.
// A phone takes its uploads along from one network to another, and a full line cuts off the others there within two seconds.
const tellUploads = time.Second

// told is what a relay heard last of the upload limit.
type told struct {
	to   *net.UnixConn
	what string
}

// sayUploads tells the relay the upload limit of the share, and where each node and device that this one hears comes from: the relay sees only their
// addresses in the tunnel. A relay hears nothing of it before there is a limit. It has m.mu.
func (m *Mesh) sayUploads() {
	e := m.exit.Load()
	if e == nil {
		return
	}
	to := e.conn.Load()
	if to == nil || m.uploads.Mbit == 0 && m.told.to != to {
		return
	}
	u := wire.Uploads{Mbit: m.uploads.Mbit, Until: m.uploads.Until, Nodes: []wire.UploadNode{}}
	if u.Mbit > 0 {
		u.Nodes = m.heard()
	}
	text := u.Text()
	if now := (told{to, string(text)}); now != m.told {
		m.told = now
		select {
		case <-e.words: // an older one that has not left yet
		default:
		}
		e.words <- text // only this puts one in
	}
}

// heard are the nodes that this one hears itself and the devices with a session, with the address that their packets come from. It has m.mu.
func (m *Mesh) heard() []wire.UploadNode {
	seen, out := m.outside.endpoints(), []wire.UploadNode{}
	for i := range m.peers {
		p := m.peers[i].Load()
		if p == nil {
			continue
		}
		if w, at := p.at(0), seen[p.key]; w != nil && w.missed < misses && at.IsValid() {
			out = append(out, wire.UploadNode{Name: p.String(), Addr: netip.AddrFrom4(p.addr), At: at.Addr().Unmap()})
		}
	}
	for i := range m.clients {
		if c := m.clients[i].Load(); c != nil && c.peer.HasSession() && seen[c.key].IsValid() {
			addr := netip.AddrFrom4(c.addr)
			out = append(out, wire.UploadNode{Name: "device " + addr.String(), Addr: addr, At: seen[c.key].Addr().Unmap()})
		}
	}
	return out
}
