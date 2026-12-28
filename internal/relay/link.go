package relay

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

const (
	// headroom is what a TUN device wants in front of a packet.
	headroom = 16
	// patience is how long the agent may take no packet. It reads all the time, so then something is wrong.
	patience = 2 * time.Second
	buffer   = 4 << 20
	// drainQuiet and drainMax bound how long an orderly stop waits for outbound
	// TCP resets to be written to the agent's socket.
	drainQuiet = 200 * time.Millisecond
	drainMax   = 2 * time.Second
)

// link is the socket to the agent.
type link struct {
	path    string
	dev     tun.Device
	test    *test
	log     *slog.Logger
	changed func(connected bool)
	uploads func(wire.Uploads)

	conn     atomic.Pointer[net.UnixConn]
	dropped  atomic.Uint64
	lastSent atomic.Int64 // unix nanoseconds of the last IP packet sent to the agent
}

// connect keeps the connection: the agent is started anew now and then.
func (l *link) connect(ctx context.Context) {
	stop := context.AfterFunc(ctx, func() {
		if c := l.conn.Load(); c != nil {
			_ = c.Close()
		}
	})
	defer stop()
	trouble := ""
	for ctx.Err() == nil {
		c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: l.path, Net: "unixpacket"})
		if err != nil {
			if err.Error() != trouble {
				trouble = err.Error()
				l.log.Warn("the agent is not there", "error", err)
			}
			wait(ctx, time.Second)
			continue
		}
		trouble = ""
		enlarge(c)
		l.conn.Store(c)
		if ctx.Err() != nil {
			_ = c.Close()
		}
		l.log.Info("connected to the agent")
		l.changed(true)
		l.in(c)
		l.conn.Store(nil)
		_ = c.Close()
		l.changed(false)
		if ctx.Err() == nil {
			l.log.Warn("the agent is gone")
			wait(ctx, 100*time.Millisecond) // one that takes the call and ends it at once is not asked all the time
		}
	}
}

// in takes the packets of the nodes until the connection ends.
func (l *link) in(c *net.UnixConn) {
	buf := make([]byte, headroom+wire.MaxUploads)
	for {
		n, err := c.Read(buf[headroom:])
		if err != nil {
			return
		}
		if message := buf[headroom : headroom+n]; wire.IsStatus(message) {
			if u, err := wire.ParseUploads(message); err == nil {
				l.uploads(u)
			}
			continue
		}
		if n > 0 && !l.test.is([4]byte(buf[headroom+12:])) { // nobody else is the tester
			_, _ = l.dev.Write([][]byte{buf[:headroom+n]}, headroom)
		}
	}
}

// out hands on what the stacks send. While there is no agent it is dropped, and TCP sends it again.
func (l *link) out() error {
	bufs, sizes := make([][]byte, l.dev.BatchSize()), make([]int, l.dev.BatchSize())
	for i := range bufs {
		bufs[i] = make([]byte, headroom+2048)
	}
	for {
		n, err := l.dev.Read(bufs, sizes, headroom)
		if err != nil {
			return errors.New("the network stack of the relay ended")
		}
		for i := range n {
			b := bufs[i][headroom : headroom+sizes[i]]
			if len(b) < 20 {
				continue
			}
			if l.test.is([4]byte(b[16:])) {
				l.test.take(b)
			} else if l.send(b) {
				l.lastSent.Store(time.Now().UnixNano())
			}
		}
	}
}

func (l *link) send(message []byte) bool {
	c := l.conn.Load()
	if c == nil {
		l.dropped.Add(1)
		return false
	}
	_ = c.SetWriteDeadline(time.Now().Add(patience))
	if _, err := c.Write(message); err != nil {
		l.dropped.Add(1)
		_ = c.Close() // connect begins again
		return false
	}
	return true
}

// drain waits until outbound IP packets to the agent have gone quiet for quiet,
// or until limit passes, or the agent disconnects.
func (l *link) drain(quiet, limit time.Duration) {
	if l.conn.Load() == nil {
		return
	}
	start := time.Now()
	deadline := start.Add(limit)
	for {
		if l.conn.Load() == nil {
			return
		}
		last := time.Unix(0, l.lastSent.Load())
		if last.Before(start) {
			last = start
		}
		until := last.Add(quiet)
		if until.After(deadline) {
			until = deadline
		}
		wait := time.Until(until)
		if wait <= 0 {
			return
		}
		time.Sleep(min(wait, 20*time.Millisecond))
	}
}

// say tells the agent a status, when it is there.
func (l *link) say(status []byte) {
	if l.conn.Load() != nil && len(status) <= wire.MaxStatus {
		l.send(status)
	}
}

// enlarge asks for more than the few dozen packets that the kernel holds otherwise. Without rights it gives what the machine allows; then the
// stack waits a little.
func enlarge(c *net.UnixConn) {
	raw, err := c.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, buffer)
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, buffer)
	})
}
