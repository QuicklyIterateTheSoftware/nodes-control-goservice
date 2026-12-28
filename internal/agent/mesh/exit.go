package mesh

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

const (
	// retryExit is after how many ticks a socket that could not be opened is tried again.
	retryExit = int(30 * time.Second / tick)
	// relayBuffer is what each direction of the socket holds in the kernel. Its default holds a few dozen packets, less than one burst.
	relayBuffer = 4 << 20
	// relayPatience is how long a relay may take no packet. Then it is taken for dead, and the buffers are free again.
	relayPatience = 2 * time.Second
)

// exit is the socket at which the relay of this node's share gets its packets, one in each message. The relay is a container and calls;
// there is one at a time, and the newest one counts.
type exit struct {
	m     *Mesh
	ln    *net.UnixListener
	conn  atomic.Pointer[net.UnixConn]
	said  atomic.Pointer[said]
	queue chan *pkt
	words chan []byte // the newest one for the relay
	done  chan struct{}
	wg    sync.WaitGroup
}

// said is the last word of a relay on its connection.
type said struct {
	by     *net.UnixConn
	status wire.Status
	at     time.Time
}

// keepExit opens the socket when this node shares a network, and closes it when it does not. It has m.mu.
func (m *Mesh) keepExit() {
	all := m.shares.Load()
	want := m.o.Relay != "" && m.ctx.Err() == nil && all != nil && slices.ContainsFunc(*all, func(s shared) bool { return s.own })
	if !want {
		m.noExit = ""
		m.closeExit()
		return
	}
	if m.exit.Load() != nil {
		return
	}
	e, err := m.openExit(m.o.Relay)
	if err != nil {
		if m.noExit != err.Error() {
			m.o.Log.Error("the socket for the relay cannot be opened", "error", err)
		}
		m.noExit = err.Error()
		return
	}
	m.noExit = ""
	m.exit.Store(e)
}

func (m *Mesh) closeExit() {
	if e := m.exit.Swap(nil); e != nil {
		e.close()
	}
}

func (m *Mesh) openExit(path string) (*exit, error) {
	// The directory is what the container gets: the socket is another one after each start. Who may come this far is said by the
	// directories above, which only the agent and root can enter.
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o755); err != nil { // whatever the umask is
		return nil, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	ln, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o666); err != nil { // root in the container has no right to pass this by
		_ = ln.Close()
		return nil, err
	}
	// Half of it is less than all other nodes together may fill, so a relay that hangs does not stop what this node passes on.
	e := &exit{m: m, ln: ln, queue: make(chan *pkt, m.pool.most/4), words: make(chan []byte, 1), done: make(chan struct{})}
	e.wg.Go(e.accept)
	e.wg.Go(e.write)
	return e, nil
}

func (e *exit) close() {
	close(e.done)
	_ = e.ln.Close()
	if c := e.conn.Swap(nil); c != nil {
		_ = c.Close()
	}
	e.wg.Wait()
	e.drain()
}

func (e *exit) closed() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

// put loses no buffer when the socket closes meanwhile.
func (e *exit) put(q *pkt) bool {
	ok := true
	select {
	case e.queue <- q:
	default:
		e.m.busy.Add(1)
		e.m.pool.put(q)
		ok = false
	}
	if e.closed() {
		e.drain()
	}
	return ok
}

func (e *exit) drain() {
	for {
		select {
		case q := <-e.queue:
			e.m.pool.put(q)
		default:
			return
		}
	}
}

func (e *exit) accept() {
	for {
		c, err := e.ln.AcceptUnix()
		if e.closed() {
			if err == nil {
				_ = c.Close()
			}
			return
		}
		if err != nil { // no file left, for example
			select {
			case <-e.done:
				return
			case <-time.After(time.Second):
			}
			continue
		}
		enlarge(c)
		if before := e.conn.Swap(c); before != nil {
			_ = before.Close()
		}
		if e.closed() { // close may have looked before the Swap
			_ = c.Close()
			return
		}
		e.m.o.Log.Info("the relay is there")
		e.m.changed()
		e.wg.Go(func() { e.read(c) })
	}
}

// enlarge asks for relayBuffer, whatever the machine allows a process without rights.
func enlarge(c *net.UnixConn) {
	raw, err := c.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		for force, plain := range map[int]int{unix.SO_SNDBUFFORCE: unix.SO_SNDBUF, unix.SO_RCVBUFFORCE: unix.SO_RCVBUF} {
			if syscall.SetsockoptInt(int(fd), unix.SOL_SOCKET, force, relayBuffer) != nil {
				_ = syscall.SetsockoptInt(int(fd), unix.SOL_SOCKET, plain, relayBuffer)
			}
		}
	})
}

func (e *exit) read(c *net.UnixConn) {
	const offset = 16
	buf := make([]byte, offset+2048)
	for {
		n, err := c.Read(buf[offset:])
		if err != nil {
			break
		}
		if message := buf[offset : offset+n]; wire.IsStatus(message) {
			e.hear(c, message)
			continue
		}
		e.m.fromRelay(buf[:offset+n], offset, time.Now())
	}
	e.gone(c)
}

func (e *exit) hear(c *net.UnixConn, message []byte) {
	s, err := wire.ParseStatus(message)
	if err != nil {
		e.m.refused.Add(1)
		return
	}
	before := e.said.Swap(&said{c, s, time.Now()})
	if before == nil || before.by != c || before.status.Check != s.Check || before.status.Problem != s.Problem {
		e.m.changed()
	}
}

func (e *exit) gone(c *net.UnixConn) {
	_ = c.Close()
	if e.conn.CompareAndSwap(c, nil) {
		e.m.o.Log.Warn("the relay is gone")
		e.m.changed()
	}
}

func (e *exit) write() {
	for {
		select {
		case <-e.done:
			return
		case q := <-e.queue:
			e.send(q.bytes())
			e.m.pool.put(q)
		case message := <-e.words:
			e.send(message)
		}
	}
}

func (e *exit) send(message []byte) {
	if c := e.conn.Load(); c != nil {
		_ = c.SetWriteDeadline(time.Now().Add(relayPatience))
		if _, err := c.Write(message); err != nil {
			e.gone(c)
		}
	}
}

// Relay reports whether the relay of this node's share is connected and what it says of itself, or why the socket for it is not open.
func (m *Mesh) Relay() (up bool, now wire.Status, problem string) {
	if e := m.exit.Load(); e != nil {
		c := e.conn.Load()
		if c == nil {
			return false, now, ""
		}
		// What another one said, or this one long ago, says nothing of now.
		if s := e.said.Load(); s != nil && s.by == c && time.Since(s.at) < wire.Silent {
			return true, s.status, ""
		}
		return true, wire.Status{Problem: "the relay says nothing"}, ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return false, now, m.noExit
}
