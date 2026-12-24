package mesh

import (
	"context"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	mathrand "math/rand/v2"
	"net/netip"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"
	"golang.zx2c4.com/wireguard/conn"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// Questions to other agents outside the tunnels, from WireGuard's own port to WireGuard's own port (section 9.2 of
// the contract).

const (
	questionSize = 96
	question     = "\xf1nodes-q"
	answer       = "\xf1nodes-a"
	tries        = 3
	patience     = 2 * time.Second
	tolerance    = 2 * time.Minute
	remember     = 5 * time.Minute
	// maxRemembered bounds the memory of answered questions, and one node may have a part of it only.
	maxRemembered     = 16 << 10
	maxRememberedNode = 5 * 300
	retest            = time.Hour
	asking            = 16 // at the same time
)

type questions struct {
	m       *Mesh
	private *ecdh.PrivateKey
	bind    conn.Bind
	total   *rate.Limiter
	slots   chan struct{}

	mu      sync.Mutex
	self    [16]byte
	nodes   map[[16]byte]*asker
	waiting map[[16]byte]*pending // by the random bytes
	tests   map[test]*state
}

// asker is what is known of a node that may ask, and may be asked.
type asker struct {
	id     [16]byte
	key    string
	hmac   []byte
	rate   *rate.Limiter
	seen   map[[16]byte]time.Time // the random bytes that were answered
	recent []time.Time            // the answers of the last second
}

type pending struct {
	node *asker
	at   netip.AddrPort
	raw  [64]byte
	sent time.Time
	took chan time.Duration
}

type test struct {
	peer string
	at   netip.AddrPort
}

type state struct {
	result  *control.TestResult
	due     time.Time
	running bool
}

func newQuestions(m *Mesh, private *ecdh.PrivateKey, results []control.TestResult) *questions {
	q := &questions{
		m: m, private: private, slots: make(chan struct{}, asking),
		// At most 60 in any minute: 15 at once and 45 more.
		total: rate.NewLimiter(rate.Every(time.Minute/45), 15),
		nodes: map[[16]byte]*asker{}, waiting: map[[16]byte]*pending{}, tests: map[test]*state{},
	}
	for _, r := range results {
		if a, err := netip.ParseAddr(r.Address); err == nil {
			q.tests[test{r.Peer, netip.AddrPortFrom(a, uint16(r.Port))}] = &state{result: &r, due: later(r.TestedAt)}
		}
	}
	return q
}

func later(last time.Time) time.Time {
	return last.Add(retest + time.Duration(mathrand.Int64N(int64(retest/6))))
}

func testKey(private *ecdh.PrivateKey, public string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(public)
	if err != nil {
		return nil, err
	}
	peer, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return nil, err
	}
	secret, err := private.ECDH(peer)
	if err != nil {
		return nil, err
	}
	return hkdf.Key(sha256.New, secret, nil, "qits nodes test v1", 32)
}

// want takes over who may ask, and what is to be tested.
func (q *questions) want(l *control.List) {
	q.mu.Lock()
	defer q.mu.Unlock()
	self, err := uuid.Parse(l.Self.ID)
	if err != nil {
		return
	}
	q.self = self
	nodes, tests := map[[16]byte]*asker{}, map[test]*state{}
	for _, p := range l.Peers {
		id, err := uuid.Parse(p.ID)
		if err != nil {
			continue
		}
		if old := q.nodes[id]; old != nil && old.key == p.Key {
			nodes[id] = old
		} else if key, err := testKey(q.private, p.Key); err == nil {
			// At most 12 in any minute: 3 at once and 9 more.
			nodes[id] = &asker{id: id, key: p.Key, hmac: key, rate: rate.NewLimiter(rate.Every(time.Minute/9), tries), seen: map[[16]byte]time.Time{}}
		}
		if p.Test == nil {
			continue
		}
		for _, a := range p.Test.Addrs {
			t := test{p.ID, netip.AddrPortFrom(a, p.Test.Port)}
			if tests[t] = q.tests[t]; tests[t] == nil {
				tests[t] = &state{}
			}
		}
	}
	q.nodes, q.tests = nodes, tests
}

func (q *questions) all() []control.TestResult {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := []control.TestResult{}
	for _, s := range q.tests {
		if s.result != nil {
			out = append(out, *s.result)
		}
	}
	return out
}

// due starts the tests whose time has come.
func (q *questions) due(now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for t, s := range q.tests {
		if s.running || now.Before(s.due) {
			continue
		}
		p := q.m.byID(t.peer)
		if p == nil {
			continue
		}
		select {
		case q.slots <- struct{}{}:
		default:
			return
		}
		s.running = true
		go func() {
			took := q.ask(q.m.ctx, p, t.at, tries)
			<-q.slots
			if q.m.ctx.Err() != nil {
				return
			}
			tested := q.m.o.Now().UTC().Truncate(time.Second)
			q.mu.Lock()
			s.running, s.due = false, later(time.Now())
			s.result = &control.TestResult{Peer: t.peer, Address: t.at.Addr().String(), Port: int(t.at.Port()), TestedAt: tested}
			if took > 0 {
				s.result.RoundTripMicros = max(took.Microseconds(), 1)
			}
			q.mu.Unlock()
			q.m.changed()
		}()
	}
}

func (m *Mesh) byID(id string) *peer {
	for i := range m.peers {
		if p := m.peers[i].Load(); p != nil && p.id == id {
			return p
		}
	}
	return nil
}

func sign(b, key []byte) {
	h := hmac.New(sha256.New, key)
	h.Write(b[:64])
	h.Sum(b[64:64])
}

// ask asks a node at an address, up to most times. It returns how long the answer took, or 0 when none came.
func (q *questions) ask(ctx context.Context, p *peer, at netip.AddrPort, most int) time.Duration {
	id, err := uuid.Parse(p.id)
	if err != nil {
		return 0
	}
	q.mu.Lock()
	node, self := q.nodes[id], q.self
	q.mu.Unlock()
	to, err := q.bind.ParseEndpoint(at.String())
	if node == nil || err != nil {
		return 0
	}
	var open [][16]byte
	defer func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		for _, id := range open {
			delete(q.waiting, id)
		}
	}()
	took := make(chan time.Duration, tries) // an answer to any of the questions
	for i := range most {
		if node.rate.Wait(ctx) != nil || q.total.Wait(ctx) != nil {
			return 0
		}
		b := make([]byte, questionSize)
		copy(b, question)
		copy(b[8:], self[:])
		copy(b[24:], id[:])
		_, _ = rand.Read(b[40:56])
		binary.BigEndian.PutUint64(b[56:], uint64(q.m.o.Now().UnixMilli()))
		sign(b, node.hmac)
		random := [16]byte(b[40:56])
		open = append(open, random)
		q.mu.Lock()
		q.waiting[random] = &pending{node: node, at: at, raw: [64]byte(b[:64]), sent: time.Now(), took: took}
		q.mu.Unlock()
		_ = q.bind.Send([][]byte{b}, to)
		wait := time.Second
		if i == most-1 {
			wait = patience
		}
		select {
		case <-ctx.Done():
			return 0
		case t := <-took:
			if t <= patience {
				return max(t, 1)
			}
		case <-time.After(wait):
		}
	}
	return 0
}

// receive takes a datagram that begins like a question or an answer.
func (q *questions) receive(b []byte, from conn.Endpoint) {
	if len(b) != questionSize {
		return
	}
	switch string(b[:8]) {
	case question:
		if reply := q.reply(b); reply != nil {
			_ = q.bind.Send([][]byte{reply}, from)
		}
	case answer:
		q.mu.Lock()
		defer q.mu.Unlock()
		p := q.waiting[[16]byte(b[40:56])]
		if p == nil || p.node.id != [16]byte(b[8:24]) || q.self != [16]byte(b[24:40]) || string(b[40:64]) != string(p.raw[40:64]) ||
			from.DstToString() != p.at.String() || !signed(b, p.node.hmac) {
			return
		}
		delete(q.waiting, [16]byte(b[40:56]))
		p.took <- time.Since(p.sent)
	}
}

func signed(b, key []byte) bool {
	want := make([]byte, 96)
	copy(want, b[:64])
	sign(want, key)
	return hmac.Equal(want[64:], b[64:96])
}

// reply is the answer to a question, or nil for silence.
func (q *questions) reply(b []byte) []byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	node, now := q.nodes[[16]byte(b[8:24])], time.Now()
	if node == nil || q.self != [16]byte(b[24:40]) || !signed(b, node.hmac) {
		return nil
	}
	if d := q.m.o.Now().Sub(time.UnixMilli(int64(binary.BigEndian.Uint64(b[56:])))); d > tolerance || d < -tolerance {
		return nil
	}
	for len(node.recent) > 0 && now.Sub(node.recent[0]) >= time.Second {
		node.recent = node.recent[1:]
	}
	id := [16]byte(b[40:56])
	if _, known := node.seen[id]; known || len(node.recent) >= 5 {
		return nil
	}
	if len(node.seen) >= maxRememberedNode || q.remembered() >= maxRemembered {
		for _, n := range q.nodes {
			for k, at := range n.seen {
				if now.Sub(at) > remember {
					delete(n.seen, k)
				}
			}
		}
		if len(node.seen) >= maxRememberedNode || q.remembered() >= maxRemembered {
			return nil
		}
	}
	node.seen[id] = now
	node.recent = append(node.recent, now)
	out := make([]byte, questionSize)
	copy(out, answer)
	copy(out[8:], b[24:40])
	copy(out[24:], b[8:24])
	copy(out[40:], b[40:64])
	sign(out, node.hmac)
	return out
}

func (q *questions) remembered() (n int) {
	for _, node := range q.nodes {
		n += len(node.seen)
	}
	return n
}

// socket is WireGuard's UDP socket, with the questions taken out: WireGuard's own messages begin with 1 to 4.
//
// Datagrams from and to the addresses inside the tunnels are dropped. The outer source of a valid datagram can be
// forged, and WireGuard answers there: the answers would go into this machine's own tunnel, and out of it again.
type socket struct {
	conn.Bind
	questions *questions
}

func (s *socket) Send(bufs [][]byte, to conn.Endpoint) error {
	if control.Inside(to.DstIP()) {
		s.questions.m.refused.Add(uint64(len(bufs)))
		return errInside
	}
	return s.Bind.Send(bufs, to)
}

var errInside = errors.New("an address inside the tunnels")

func (s *socket) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	fns, actual, err := s.Bind.Open(port)
	for i, f := range fns {
		fns[i] = func(bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
			n, err := f(bufs, sizes, eps)
			for i := range n {
				if sizes[i] > 0 && control.Inside(eps[i].DstIP()) {
					s.questions.m.refused.Add(1)
					sizes[i] = 0
				}
				if sizes[i] > 0 && bufs[i][0] == question[0] {
					s.questions.receive(bufs[i][:sizes[i]], eps[i])
					sizes[i] = 0 // skipped by WireGuard
				}
			}
			return n, err
		}
	}
	return fns, actual, err
}
