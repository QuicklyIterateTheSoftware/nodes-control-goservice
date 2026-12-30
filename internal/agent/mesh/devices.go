package mesh

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/wireguard/device"
)

// The phones and WireGuard clients of people. This node is their entrance when its list has some. Each is one more peer of the outside
// tunnel, with one address. What it sends goes to the relay of this node's share, to that of another node as passing.go has it, or nowhere:
// no packet of a device ever comes to the kernel, to another node itself or to another device.

const (
	portHTTPS = 443
	portDNS   = 53
	// recent is how long after its last handshake a device is called when the agent starts. An older place may be somebody else's by now.
	recent = 15 * time.Minute
)

// client is one device: one key at one address.
type client struct {
	id, key string // these never change
	addr    [4]byte
	share   share
	peer    *device.Peer
	seen    time.Time // the last handshake with an agent before this one
}

// Client is what is known of a device.
type Client struct {
	ID string
	// At is where its last packet came from, not valid when none ever did.
	At netip.AddrPort
	// Seen is when it last made a session, zero when it never did.
	Seen time.Time
}

func ofDevices(a []byte) bool {
	net := control.Devices.Addr().As4()
	return [3]byte(a) == [3]byte(net[:])
}

// dropDevices ends those that are not in the list any more, before anybody else gets their key or address. It has m.mu.
func (m *Mesh) dropDevices(l *control.List) {
	want := map[byte]control.Device{}
	for _, d := range l.Self.Devices {
		want[d.N()] = d
	}
	for i := range m.clients {
		c := m.clients[i].Load()
		if c == nil || want[byte(i)].ID == c.id && want[byte(i)].Key == c.key {
			continue
		}
		m.clients[i].Store(nil)
		m.outside.remove(c.key)
		m.o.Log.Info("device removed", "device", c.id, "address", netip.AddrFrom4(c.addr))
	}
}

// addDevices lets the new ones in. It has m.mu.
func (m *Mesh) addDevices(l *control.List) {
	for _, d := range l.Self.Devices {
		if m.clients[d.N()].Load() != nil {
			continue
		}
		c := &client{id: d.ID, key: d.Key, addr: d.Addr.As4(), share: share{most: int32(m.o.Memory.waiting / 16), of: &m.devices}}
		config, call := "replace_allowed_ips=true\nallowed_ip="+d.Addr.String()+"/32\n", false
		for _, k := range m.o.Clients {
			if k.ID != d.ID {
				continue
			}
			c.seen = k.Seen
			if at := netip.AddrPortFrom(k.At.Addr().Unmap(), k.At.Port()); control.Dialable(at.Addr()) && at.Port() != 0 {
				config, call = "endpoint="+at.String()+"\n"+config, time.Since(k.Seen) < recent
			}
		}
		m.outside.peers[d.Key] = config
		m.outside.set(d.Key, config)
		raw, _ := base64.StdEncoding.DecodeString(d.Key)
		if c.peer = m.outside.dev.LookupPeer(device.NoisePublicKey(raw)); c.peer == nil {
			delete(m.outside.peers, d.Key) // WireGuard refused it, and set has said so
			continue
		}
		m.clients[d.N()].Store(c)
		m.o.Log.Info("device added", "device", c.id, "address", d.Addr.String())
		if call { // it does not know that this agent is a new one, and would notice only after 15 s
			_ = c.peer.SendHandshakeInitiation(false)
		}
	}
}

// fromDevice takes a packet from an address of the devices, which WireGuard ties to the key.
func (m *Mesh) fromDevice(b []byte, now time.Time) {
	c, s := m.clients[b[15]].Load(), m.shared([4]byte(b[16:20]))
	switch {
	case c == nil || c.addr != [4]byte(b[12:16]) || s == nil || !forDevices(b, 2, [4]byte(b[16:20]), s):
		m.refused.Add(1)
	case s.own:
		m.relay(&c.share, b)
	default:
		m.passOn(c, b, now)
	}
}

// toDevice takes a packet of the relay for one. The relay begins no connections, so one that does is refused.
func (m *Mesh) toDevice(s *shared, b []byte) {
	c := m.clients[b[19]].Load()
	if c == nil || c.addr != [4]byte(b[16:20]) || !forDevices(b, 0, [4]byte(b[12:16]), s) || b[9] == protocolTCP && b[ipHeader+13]&(tcpSyn|tcpAck) == tcpSyn {
		m.refused.Add(1)
		return
	}
	m.toClient(c, b)
}

// toClient sends a packet to a device.
func (m *Mesh) toClient(c *client, b []byte) {
	if !c.peer.HasSession() { // as with nodes, nothing waits for one: TCP sends it again
		m.busy.Add(1)
		_ = c.peer.SendHandshakeInitiation(false) // at most every 5 s
		return
	}
	q := m.pool.get(&c.share, len(b))
	if q != nil {
		copy(q.b[:], b)
	}
	m.outside.put(q, false)
}

// forDevices reports whether a packet belongs to what a device may use, whatever else the share has: HTTPS at any address, and DNS at the
// first one, where the relay has it, of this node's own share only. The port is at the offset in the header, and at is the address on the side of the share.
func forDevices(b []byte, port int, at [4]byte, s *shared) bool {
	if len(b) > MaxMTU || binary.BigEndian.Uint16(b[6:])&0x3fff != 0 { // a fragment has no ports
		return false
	}
	switch {
	case b[9] == protocolTCP && len(b) >= ipHeader+tcpHeader:
	case b[9] == protocolUDP && len(b) >= ipHeader+udpHeader:
	default:
		return false
	}
	n := binary.BigEndian.Uint16(b[ipHeader+port:])
	if netip.AddrFrom4(at) == s.subnet.Addr().Next() {
		return s.own && n == portDNS
	}
	return n == portHTTPS && b[9] == protocolTCP
}

// Clients are the devices of the list, and what is known of each.
func (m *Mesh) Clients() (out []Client) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var at map[string]netip.AddrPort
	var seen map[string]time.Time
	for i := range m.clients {
		c := m.clients[i].Load()
		if c == nil {
			continue
		}
		if at == nil {
			at, seen = m.outside.endpoints(), m.outside.handshakes()
		}
		k := Client{ID: c.id, At: at[c.key], Seen: c.seen}
		if now := seen[c.key]; !now.IsZero() {
			k.Seen = now
		}
		out = append(out, k)
	}
	return out
}

// handshakes are the times of the peers' last ones, by key.
func (t *tunnel) handshakes() map[string]time.Time {
	out := map[string]time.Time{}
	raw, err := t.dev.IpcGet() // it has the private key in it, too: it stays in here
	if err != nil {
		return out
	}
	key := ""
	for line := range strings.SplitSeq(raw, "\n") {
		if v, ok := strings.CutPrefix(line, "public_key="); ok {
			b, _ := hex.DecodeString(v)
			key = base64.StdEncoding.EncodeToString(b)
		} else if v, ok := strings.CutPrefix(line, "last_handshake_time_sec="); ok {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				out[key] = time.Unix(n, 0)
			}
		}
	}
	return out
}
