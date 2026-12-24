package mesh

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.zx2c4.com/wireguard/conn"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// The example of docs/contract.md, section 9.2.
func TestTheQuestionsAreThoseOfTheContract(t *testing.T) {
	t.Parallel()
	private := func(b byte) *ecdh.PrivateKey {
		k, err := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{b}, 32))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	public := func(k *ecdh.PrivateKey) string { return base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()) }
	a, b := private(1), private(2)
	key, err := testKey(a, public(b))
	if err != nil || hex.EncodeToString(key) != "4f4266d92c8088425ceb537cc35cc11c06a730167a567bd859b316d8fa031567" {
		t.Fatalf("the key is %x, %v", key, err)
	}
	idA, idB := uuid.MustParse("0198c0de-0000-7000-8000-000000000002"), uuid.MustParse("0198c0de-0000-7000-8000-000000000003")
	now := time.UnixMilli(1767600000000)
	ask := func(random byte, at time.Time) []byte {
		q := make([]byte, questionSize)
		copy(q, question)
		copy(q[8:], idA[:])
		copy(q[24:], idB[:])
		copy(q[40:], bytes.Repeat([]byte{random}, 16))
		binary.BigEndian.PutUint64(q[56:], uint64(at.UnixMilli()))
		sign(q, key)
		return q
	}
	q := ask(3, now)
	if hex.EncodeToString(q[64:]) != "1ff86457be50cc44eabcbfcdaa9157311c7bda680ab2b34a233b678671178cd8" {
		t.Errorf("the question's HMAC is %x", q[64:])
	}

	asked := newQuestions(&Mesh{o: Options{Now: func() time.Time { return now }}}, b, nil)
	l := &control.List{}
	l.Self.ID = idB.String()
	asked.want(l)
	if asked.reply(q) != nil {
		t.Error("a stranger gets an answer")
	}
	l.Peers = []control.Peer{{Node: control.Node{ID: idA.String(), Key: public(a)}}}
	asked.want(l)
	for name, wrong := range map[string][]byte{
		"an old one": ask(4, now.Add(-121*time.Second)), "one from the future": ask(5, now.Add(121*time.Second)),
		"a changed one":   append(append([]byte{}, q[:60]...), append([]byte{q[60] ^ 1}, q[61:]...)...),
		"one for another": func() []byte { w := ask(6, now); copy(w[24:], idA[:]); sign(w, key); return w }(),
	} {
		if asked.reply(wrong) != nil {
			t.Errorf("%s gets an answer", name)
		}
	}
	got := asked.reply(q)
	if got == nil || string(got[:8]) != answer || hex.EncodeToString(got[64:]) != "5abaa60579894db8d3fb492c896d1f068f36a68bf4c45879cdacdb999af0502d" {
		t.Errorf("the answer is %x", got)
	}
	if asked.reply(q) != nil {
		t.Error("the same question gets a second answer")
	}
	answers := 0
	for i := range byte(20) {
		if asked.reply(ask(100+i, now)) != nil {
			answers++
		}
	}
	if answers != 4 { // and the one above
		t.Errorf("%d answers in a second", answers+1)
	}
}

type counting struct {
	conn.Bind
	sent chan netip.AddrPort
}

func (c counting) Send(b [][]byte, to conn.Endpoint) error {
	c.sent <- netip.MustParseAddrPort(to.DstToString())
	return c.Bind.Send(b, to)
}

// The test that a list asks for: the answers become results, and nothing makes a node send many questions.
func TestQuestionsThatTheListAsksFor(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 5*time.Millisecond)
	a, b := w.add(3, "a", "192.168.1.3", "", false), w.add(4, "b", "192.168.1.4", "", false)
	w.start()
	sent := make(chan netip.AddrPort, 10000)
	a.mesh.questions.bind = counting{a.machine, sent}
	addrs := func(s ...string) (out []netip.Addr) {
		for _, x := range s {
			out = append(out, netip.MustParseAddr(x))
		}
		return out
	}
	l := w.list(a)
	l.Peers[0].Test = &control.Test{Addrs: addrs("192.168.1.4", "192.168.1.99"), Port: 27812}
	if err := a.mesh.Apply(l); err != nil {
		t.Fatal(err)
	}
	eventually(t, "two results", 15*time.Second, func() bool { return len(a.mesh.Results()) == 2 })
	for _, r := range a.mesh.Results() {
		if r.Peer != b.ID || r.Port != 27812 || (r.Address == "192.168.1.4") != (r.RoundTripMicros > 9000 && r.RoundTripMicros < 1e6) {
			t.Errorf("%+v", r)
		}
	}
	if n := len(sent); n != 4 {
		t.Errorf("%d questions, not 1 and 3", n)
	}
	// A list that changes all the time.
	start := time.Now()
	for i := 0; time.Since(start) < 8*time.Second; i++ {
		l.Peers[0].Test.Addrs = []netip.Addr{netip.AddrFrom4([4]byte{192, 168, 1, byte(100 + i%100)})}
		if err := a.mesh.Apply(l); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if n := len(sent); n > 7 {
		t.Errorf("%d questions within some 15 s", n)
	}
}
