package mesh

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/blake2s"
	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/wireguard/device"
)

// The measured agent runs in a process of its own, so that its memory is only its own.
const childEnv = "NODES_AGENT_TEST_LIMIT_MIB"

func TestMain(m *testing.M) {
	if mib, err := strconv.ParseInt(os.Getenv(childEnv), 10, 64); err == nil {
		if err := child(mib << 20); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

type order struct {
	Key  []byte
	Port int
	List control.List
}

// quiet is a kernel that drops what it gets, and sends to everybody all the time.
type quiet struct {
	agenttest.Cable
	to   [][]byte
	next int
}

func (q *quiet) BatchSize() int                       { return 128 }
func (q *quiet) Close() error                         { return nil }
func (q *quiet) Write(b [][]byte, _ int) (int, error) { return len(b), nil }
func (q *quiet) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	time.Sleep(time.Millisecond)
	for i := range bufs {
		sizes[i] = copy(bufs[i][offset:], q.to[q.next%len(q.to)])
		q.next++
	}
	return len(bufs), nil
}

// Events has none.
func (*quiet) Events() <-chan tun.Event { return nil }

func child(limit int64) error {
	in := bufio.NewReader(os.Stdin)
	first, err := in.ReadBytes('\n')
	if err != nil {
		return err
	}
	var o order
	if err := json.Unmarshal(first, &o); err != nil {
		return err
	}
	memory, err := Divide(limit)
	if err != nil {
		return err
	}
	debug.SetMemoryLimit(memory.Soft)
	q := &quiet{}
	for i, p := range o.List.Peers {
		if i%2 == 0 { // every second packet for a node that is there: the others are dropped before a tunnel
			p = o.List.Peers[i/2%7]
		}
		q.to = append(q.to, raw(17, o.List.Self.Addr, p.Addr, append([]byte{0x10, 0, 0x10, 0, 4, 236, 0, 0}, make([]byte, 1252)...)))
	}
	m, err := Start(Options{PrivateKey: o.Key, Port: o.Port, Memory: memory, TUN: q, Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, &o.List)
	if err != nil {
		return err
	}
	fmt.Println("up")
	for { // each line on stdin is answered with the counts
		if _, err := in.ReadBytes('\n'); err != nil {
			return nil
		}
		raw, _ := json.Marshal(m.Counts())
		fmt.Printf("%s\n", raw)
	}
}

// initiation is a handshake with random content that passes WireGuard's first check, as anybody can send it who
// knows the public key.
func initiation(public string) []byte {
	key, _ := base64.StdEncoding.DecodeString(public)
	p := make([]byte, 148)
	_, _ = rand.Read(p[4:116])
	p[0] = 1
	mac := blake2s.Sum256(append([]byte("mac1----"), key...))
	h, _ := blake2s.New128(mac[:])
	h.Write(p[:116])
	copy(p[116:], h.Sum(nil))
	return p
}

// A gateway in a network of 253 nodes, with all its tunnels: one node floods it with packets for everybody, others
// flood it with handshakes, and its own machine sends to everybody. It stays below its limit, and two nodes still
// reach each other through it.
func TestAFloodStaysBelowTheLimit(t *testing.T) {
	agenttest.Measures(t)
	// One after the other: each has eight agents and a flood, which takes all processors that there are.
	for _, mib := range []int{64, 128} {
		t.Run(strconv.Itoa(mib)+" MiB", func(t *testing.T) {
			w := newWorld(t, 0)
			w.limit = MinLimit // of the others, which are all in this process
			gate := w.onLoopback(1, "gate", true)
			for n := byte(2); n < 6; n++ {
				w.onLoopback(n, fmt.Sprintf("g%d", n), true)
			}
			flooder, x, y := w.onLoopback(6, "flooder", false), w.onLoopback(7, "x", false), w.onLoopback(8, "y", false)
			joined := slices.Clone(w.nodes)
			for n := 9; n < 255; n++ {
				key := make([]byte, 32)
				_, _ = rand.Read(key)
				w.nodes = append(w.nodes, &node{Node: control.Node{
					ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", n), Addr: netip.AddrFrom4([4]byte{100, 97, 0, byte(n)}), Key: base64.StdEncoding.EncodeToString(key),
				}})
			}

			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), childEnv+"="+strconv.Itoa(mib))
			cmd.Stderr = os.Stderr
			in, _ := cmd.StdinPipe()
			pipe, _ := cmd.StdoutPipe()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = in.Close()
				if err := cmd.Wait(); err != nil {
					t.Errorf("the agent with %d MiB died: %v", mib, err)
				}
			})
			out := bufio.NewReader(pipe)
			first, _ := json.Marshal(order{gate.private, gate.port, *w.list(gate)})
			fmt.Fprintf(in, "%s\n", first)
			if line, err := out.ReadString('\n'); err != nil {
				t.Fatalf("the agent did not start: %q, %v", line, err)
			}
			memory := func(name string) int {
				raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", cmd.Process.Pid))
				for l := range strings.Lines(string(raw)) {
					if f := strings.Fields(l); len(f) > 1 && f[0] == name+":" {
						n, _ := strconv.Atoi(f[1])
						return n >> 10
					}
				}
				return -1
			}
			counts := func() (c Counts) {
				fmt.Fprintln(in)
				raw, err := out.ReadBytes('\n')
				if err == nil {
					err = json.Unmarshal(raw, &c)
				}
				if err != nil {
					t.Fatalf("the agent does not answer: %v", err)
				}
				return c
			}
			w.nodes = joined // only the measured agent knows all 253: each costs memory in every agent
			w.start(joined[1:]...)
			eventually(t, "x and y through the gateway", 30*time.Second, func() bool { return x.way(y) == "gateway gate" && y.way(x) == "gateway gate" })
			time.Sleep(3 * time.Second)
			idle := memory("VmRSS")

			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				content := append([]byte{4, 0, 0, 0}, make([]byte, 1300)...)
				udp := append([]byte{0x6c, 0xa4, 0x6c, 0xa4, byte((len(content) + 8) >> 8), byte(len(content) + 8), 0, 0}, content...)
				for n := 0; ; n++ {
					select {
					case <-stop:
						return
					default:
					}
					to := byte(2 + n%253)
					if n%2 == 0 { // to a node that is there: for the others nothing waits
						to = []byte{2, 3, 4, 5, 7, 8}[n/2%6]
					}
					p := raw(17, innerAddr(1, 6), innerAddr(1, to), udp)
					if n%10 == 0 {
						p = raw(17, flooder.Addr, gate.Addr, udp[:1200])
					}
					if q := flooder.mesh.pool.get(&flooder.mesh.mine, len(p)); q != nil {
						copy(q.b[:], p)
						flooder.mesh.outside.put(q, false)
					} else {
						time.Sleep(50 * time.Microsecond)
					}
				}
			})
			for range 4 {
				wg.Go(func() {
					c, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(gate.at()))
					if err != nil {
						t.Error(err)
						return
					}
					defer c.Close()
					var packets [256][]byte
					for i := range packets {
						packets[i] = initiation(gate.Key)
					}
					for i := 0; ; i++ {
						select {
						case <-stop:
							return
						default:
							_, _ = c.Write(packets[i%len(packets)])
						}
					}
				})
			}
			// Of the program file's pages the kernel takes back what it needs, so they do not count for a limit.
			answered, asked, own, before := 0, 0, 0, counts()
			for end := time.Now().Add(8 * time.Second); time.Now().Before(end); asked++ {
				if x.host.Ping(y.host, 500*time.Millisecond) == nil {
					answered++
				}
				own = max(own, memory("RssAnon"))
				time.Sleep(50 * time.Millisecond)
			}
			c, peak := counts(), memory("VmHWM")
			close(stop)
			wg.Wait()
			t.Logf("limit %d MiB: %d MiB idle, %d MiB at most, %d without the program file; %d packets passed on, %d of its own, %d dropped as busy; %d of %d pings of others answered",
				mib, idle, peak, own, c.Forwarded-before.Forwarded, c.Sent-before.Sent, c.Busy-before.Busy, answered, asked)
			if own > mib*8/10 || own <= 0 || peak > mib {
				t.Errorf("%d and %d of %d MiB", own, peak, mib)
			}
			if answered < asked/5 { // the flood is made on the same processors: with two of them it takes half of the pings
				t.Errorf("only %d of %d pings during the flood", answered, asked)
			}
			if c.Forwarded-before.Forwarded < 10000 {
				t.Error("the flood did not get there")
			}
			eventually(t, "a ping after the flood", 5*time.Second, func() bool { return x.host.Ping(y.host, time.Second) == nil })
		})
	}
}

// With the smallest number of buffers everything is slow at worst, and never stands still for good.
func TestTheSmallestBuffersStillWork(t *testing.T) {
	t.Parallel()
	least := device.MinBuffers(maxTunnels, maxTunnels+1, batch)
	w, a, b, _, _ := home(t, 0)
	w.memory = &Memory{receive: least, send: least, waiting: 1000}
	a.ports, b.ports = []control.Port{{TCP: true, Port: 80}}, []control.Port{{TCP: true, Port: 80}}
	w.start()
	both(t, a, b, "direct", 25*time.Second)
	there, back := agenttest.NewStream(t, a.host, b.host, 80, 60000), agenttest.NewStream(t, b.host, a.host, 80, 60000)
	time.Sleep(4 * time.Second)
	w.net.Cut("a", "b", "lan", true)
	both(t, a, b, "gateway g1", 10*time.Second)
	time.Sleep(3 * time.Second)
	end(t, there, back)
	time.Sleep(200 * time.Millisecond)
	// What is left in use are the batches that the reading routines hold.
	if receive, send := a.mesh.buffers.Used(); receive > 2*(maxTunnels+1)*batch || send > 2*(maxTunnels+1)*batch {
		t.Errorf("%d and %d buffers are not given back", receive, send)
	}
	if used := a.mesh.mine.used.Load(); used > 5 {
		t.Errorf("%d waiting packets are not given back", used)
	}
}

func TestDivide(t *testing.T) {
	t.Parallel()
	for mib := int64(64); mib <= 4096; mib++ {
		m, err := Divide(mib << 20)
		if err != nil {
			t.Fatal(err)
		}
		if all := int64((m.receive+m.send)*device.BufferBytes) + int64(m.waiting)*1440; m.Soft >= mib<<20 || all > m.Soft-base {
			t.Fatalf("%d MiB: %+v", mib, m)
		}
	}
	if _, err := Divide(63 << 20); err == nil {
		t.Error("63 MiB are enough")
	}
}

func TestThroughput(t *testing.T) {
	const payload = 16 << 20
	w := newWorld(t, 0)
	w.onLoopback(1, "g1", true)
	a, b := w.onLoopback(3, "a", false), w.onLoopback(4, "b", false)
	b.ports = []control.Port{{TCP: true, Port: 80}, {TCP: true, Port: 81}}
	w.directs = []direct{{a, b, b.at().String()}}
	w.start()
	both(t, a, b, "direct", 25*time.Second)
	transfer := func(way string, port uint16) {
		s := agenttest.NewStream(t, a.host, b.host, port, agenttest.AsFastAsPossible)
		before, start := s.Received(), time.Now()
		eventually(t, fmt.Sprintf("%s transfer of %d bytes", way, payload), 30*time.Second, func() bool {
			return s.Received()-before >= payload
		})
		rate := float64(s.Received()-before) * 8 / 1e6 / time.Since(start).Seconds()
		t.Logf("%s: %.0f Mbit/s, all in one process", way, rate)
		if a.way(b) != way || b.way(a) != way {
			t.Errorf("%s: paths are %s and %s", way, a.way(b), b.way(a))
		}
		if err := s.End(); err != nil {
			t.Errorf("%s: %v", way, err)
		}
	}
	transfer("direct", 80)
	w.directs = nil
	w.apply()
	both(t, a, b, "gateway g1", 20*time.Second)
	transfer("gateway g1", 81)
}

func BenchmarkThroughput(b *testing.B) {
	const payload = 16 << 20
	for _, tc := range []struct {
		name   string
		direct bool
		way    string
		port   uint16
	}{
		{"direct", true, "direct", 80},
		{"gateway", false, "gateway g1", 81},
	} {
		b.Run(tc.name, func(b *testing.B) {
			w := newWorld(b, 0)
			w.onLoopback(1, "g1", true)
			a, peer := w.onLoopback(3, "a", false), w.onLoopback(4, "b", false)
			peer.ports = []control.Port{{TCP: true, Port: tc.port}}
			if tc.direct {
				w.directs = []direct{{a, peer, peer.at().String()}}
			}
			w.start()
			both(b, a, peer, tc.way, 25*time.Second)

			s := agenttest.NewStream(b, a.host, peer.host, tc.port, agenttest.AsFastAsPossible)
			b.SetBytes(payload)
			b.ResetTimer()
			for range b.N {
				target := s.Received() + payload
				deadline := time.Now().Add(30 * time.Second)
				for s.Received() < target {
					if time.Now().After(deadline) {
						b.Fatalf("%s: stalled before %d bytes", tc.way, payload)
					}
					time.Sleep(time.Millisecond)
				}
			}
			b.StopTimer()
			if a.way(peer) != tc.way || peer.way(a) != tc.way {
				b.Errorf("%s: paths are %s and %s", tc.way, a.way(peer), peer.way(a))
			}
			if err := s.End(); err != nil {
				b.Errorf("%s: %v", tc.way, err)
			}
		})
	}
}
