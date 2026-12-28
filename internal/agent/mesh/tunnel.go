package mesh

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/wireguard/device"
)

// tunnel is one WireGuard device of the agent, with its tunnel device in memory. The one for the outside (gate 0)
// has the machine's UDP port, and holds the direct connections and the tunnels to gateways. Each other one is for
// the paths through one gateway: its WireGuard packets go through the outside tunnel, so the gateway cannot read
// what is in them.
type tunnel struct {
	m    *Mesh
	gate byte // the gateway's last number, 0 for the outside
	dev  *device.Device
	mtu  int

	urgent, queue chan *pkt // to encrypt
	in            chan *pkt // to decrypt; nil for the outside

	peers map[string]string // what is configured, by key; guarded by Mesh.mu

	events chan tun.Event
	closed chan struct{}
	once   sync.Once
}

func (m *Mesh) newTunnel(gate byte, bind conn.Bind, port int) (*tunnel, error) {
	t := &tunnel{
		m: m, gate: gate, mtu: MaxMTU, peers: map[string]string{},
		urgent: make(chan *pkt, m.pool.most), queue: make(chan *pkt, m.pool.most),
		events: make(chan tun.Event), closed: make(chan struct{}),
	}
	if gate == 0 {
		t.mtu = outerMTU
	} else {
		t.in = make(chan *pkt, m.pool.most)
		bind = &inside{t: t}
	}
	t.dev = device.NewDeviceWith(m.buffers, t, bind, logger(m.o.Log))
	err := t.dev.IpcSet(fmt.Sprintf("private_key=%s\nlisten_port=%d\n", hex.EncodeToString(m.o.PrivateKey), port))
	if err == nil {
		err = t.dev.Up()
	}
	if err != nil {
		t.dev.Close()
		return nil, err
	}
	return t, nil
}

// logger passes the library's errors on, each kind at most every 10 s: some can come with each packet.
func logger(log *slog.Logger) *device.Logger {
	var mu sync.Mutex
	last, left := map[string]time.Time{}, map[string]int{}
	return &device.Logger{
		Verbosef: device.DiscardLogf,
		Errorf: func(format string, args ...any) {
			message := fmt.Sprintf(format, args...)
			if strings.Contains(message, "no known endpoint") {
				return // a node that calls, and has not called yet
			}
			mu.Lock()
			defer mu.Unlock()
			if time.Since(last[format]) < 10*time.Second {
				left[format]++
				return
			}
			log.Warn("WireGuard: "+message, "notLogged", left[format])
			last[format], left[format] = time.Now(), 0
		},
	}
}

var _ tun.Device = (*tunnel)(nil)

func (*tunnel) File() *os.File             { return nil }
func (t *tunnel) Name() (string, error)    { return fmt.Sprintf("gate %d", t.gate), nil }
func (t *tunnel) MTU() (int, error)        { return t.mtu, nil }
func (*tunnel) BatchSize() int             { return batch }
func (t *tunnel) Events() <-chan tun.Event { return t.events }
func (t *tunnel) Close() error {
	t.once.Do(func() { close(t.closed); close(t.events) })
	return nil
}

// put takes a packet to encrypt, and drops it when too many wait.
func (t *tunnel) put(p *pkt, urgent bool) {
	if p == nil {
		t.m.busy.Add(1)
		return
	}
	to := t.queue
	if urgent {
		to = t.urgent
	}
	t.queueUp(to, p)
}

// queueUp loses no buffer when the tunnel closes meanwhile.
func (t *tunnel) queueUp(to chan *pkt, p *pkt) {
	select {
	case to <- p:
	default:
		t.m.busy.Add(1)
		t.m.pool.put(p)
	}
	if t.dead() {
		t.drain()
	}
}

func (t *tunnel) drain() {
	for {
		var p *pkt
		select {
		case p = <-t.urgent:
		case p = <-t.queue:
		case p = <-t.in:
		default:
			return
		}
		t.m.pool.put(p)
	}
}

func (t *tunnel) close() {
	t.dev.Close()
	t.drain()
}

// Read gives WireGuard packets to encrypt.
func (t *tunnel) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	take := func(i int, p *pkt) {
		sizes[i] = copy(bufs[i][offset:], p.bytes())
		t.m.pool.put(p)
	}
	select {
	case p := <-t.urgent:
		take(0, p)
	default:
		select {
		case p := <-t.urgent:
			take(0, p)
		case p := <-t.queue:
			take(0, p)
		case <-t.closed:
			return 0, os.ErrClosed
		}
	}
	for n := 1; n < len(bufs); n++ {
		// Every second one, so that many short packets cannot keep the others out.
		one, other := t.urgent, t.queue
		if n%2 == 1 {
			one, other = other, one
		}
		select {
		case p := <-one:
			take(n, p)
			continue
		default:
		}
		select {
		case p := <-other:
			take(n, p)
		default:
			return n, nil
		}
	}
	return len(bufs), nil
}

// Write gets the packets that WireGuard decrypted. It has checked that the source address belongs to the key.
func (t *tunnel) Write(bufs [][]byte, offset int) (int, error) {
	t.m.arrived(t, bufs, offset)
	return len(bufs), nil
}

func keyHex(key string) string {
	raw, _ := base64.StdEncoding.DecodeString(key)
	return hex.EncodeToString(raw)
}

func (t *tunnel) set(key, config string) {
	if err := t.dev.IpcSet("public_key=" + keyHex(key) + "\n" + config); err != nil && !t.dead() {
		t.m.o.Log.Error("WireGuard refused a setting", "gate", t.gate, "error", err)
	}
}

func (t *tunnel) dead() bool {
	select {
	case <-t.closed:
		return true
	default:
		return false
	}
}

// remove returns when no packet of the peer is on its way any more.
func (t *tunnel) remove(key string) {
	if _, ok := t.peers[key]; ok {
		t.set(key, "remove=true\n")
		delete(t.peers, key)
	}
}

func (t *tunnel) setEndpoint(key string, at netip.AddrPort) {
	t.set(key, "update_only=true\nendpoint="+at.String()+"\n")
}

// call starts a handshake now, at most every 5 s.
func (t *tunnel) call(key string) {
	raw, _ := base64.StdEncoding.DecodeString(key)
	if p := t.dev.LookupPeer(device.NoisePublicKey(raw)); p != nil {
		_ = p.SendHandshakeInitiation(false)
	}
}

// session reports whether packets for the peer leave at once.
func (t *tunnel) session(key string) bool {
	raw, _ := base64.StdEncoding.DecodeString(key)
	p := t.dev.LookupPeer(device.NoisePublicKey(raw))
	return p != nil && p.HasSession()
}

// endpoints are the addresses that the peers' last packets came from, by key.
func (t *tunnel) endpoints() map[string]netip.AddrPort {
	out := map[string]netip.AddrPort{}
	raw, err := t.dev.IpcGet() // it has the private key in it, too: it stays in here
	if err != nil {
		return out
	}
	key := ""
	for line := range strings.SplitSeq(raw, "\n") {
		if v, ok := strings.CutPrefix(line, "public_key="); ok {
			b, _ := hex.DecodeString(v)
			key = base64.StdEncoding.EncodeToString(b)
		} else if v, ok := strings.CutPrefix(line, "endpoint="); ok {
			if at, err := netip.ParseAddrPort(v); err == nil {
				out[key] = at
			}
		}
	}
	return out
}

func (t *tunnel) port() int {
	raw, _ := t.dev.IpcGet()
	for line := range strings.SplitSeq(raw, "\n") {
		var n int
		if _, err := fmt.Sscanf(line, "listen_port=%d", &n); err == nil {
			return n
		}
	}
	return 0
}

// inside is the socket of a tunnel through a gateway: its datagrams go through the outside tunnel.
type inside struct {
	t    *tunnel
	mu   sync.Mutex
	open chan struct{}
}

type insideEndpoint struct{ netip.AddrPort }

func (insideEndpoint) ClearSrc()             {}
func (insideEndpoint) SrcToString() string   { return "" }
func (insideEndpoint) SrcIP() netip.Addr     { return netip.Addr{} }
func (e insideEndpoint) DstToString() string { return e.String() }
func (e insideEndpoint) DstToBytes() []byte  { b, _ := e.MarshalBinary(); return b }
func (e insideEndpoint) DstIP() netip.Addr   { return e.Addr() }

func (*inside) SetMark(uint32) error { return nil }
func (*inside) BatchSize() int       { return batch }
func (*inside) ParseEndpoint(s string) (conn.Endpoint, error) {
	at, err := netip.ParseAddrPort(s)
	return insideEndpoint{at}, err
}

func (s *inside) Open(uint16) ([]conn.ReceiveFunc, uint16, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open != nil {
		return nil, 0, conn.ErrBindAlreadyOpen
	}
	open := make(chan struct{})
	s.open = open
	return []conn.ReceiveFunc{func(bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		var p *pkt
		select {
		case p = <-s.t.in:
		case <-open:
			return 0, net.ErrClosed
		}
		for n := 0; ; {
			sizes[n] = copy(bufs[n], p.bytes()[ipHeader+udpHeader:])
			eps[n] = insideEndpoint{netip.AddrPortFrom(netip.AddrFrom4([4]byte(p.b[12:16])), innerPort)}
			s.t.m.pool.put(p)
			if n++; n == len(bufs) {
				return n, nil
			}
			select {
			case p = <-s.t.in:
			default:
				return n, nil
			}
		}
	}}, innerPort, nil
}

func (s *inside) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open != nil {
		close(s.open)
		s.open = nil
	}
	return nil
}

func (s *inside) Send(bufs [][]byte, endpoint conn.Endpoint) error {
	to, ok := endpoint.(insideEndpoint)
	if !ok {
		return conn.ErrWrongEndpointType
	}
	m := s.t.m
	for _, b := range bufs {
		n := ipHeader + udpHeader + len(b)
		p := m.pool.get(&m.mine, n)
		if p != nil {
			header(p.b[:], n, protocolUDP, inner(s.t.gate, m.n), to.Addr().As4())
			binary.BigEndian.PutUint16(p.b[20:], innerPort)
			binary.BigEndian.PutUint16(p.b[22:], innerPort)
			binary.BigEndian.PutUint16(p.b[24:], uint16(udpHeader+len(b)))
			p.b[26], p.b[27] = 0, 0
			copy(p.b[ipHeader+udpHeader:], b)
		}
		m.outside.put(p, first(b))
	}
	return nil
}
