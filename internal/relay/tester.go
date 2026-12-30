package relay

import (
	"context"
	"net/netip"
	"slices"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

const (
	testWithin = 5 * time.Second // a connection
	testRound  = 25 * time.Second
)

// test makes connections as another node does: its packets go the whole way through the relay but the socket. A listener that is open says nothing.
type test struct {
	dev tun.Device // of the relay
	own tun.Device
	net *netstack.Net
	at  [4]byte
}

func newTest(dev tun.Device) (*test, error) {
	at := netip.MustParseAddr(tester)
	own, n, err := netstack.CreateNetTUN([]netip.Addr{at}, nil, wire.MTU)
	if err != nil {
		return nil, err
	}
	return &test{dev: dev, own: own, net: n, at: at.As4()}, nil
}

func (t *test) is(addr [4]byte) bool { return addr == t.at }

func (t *test) take(packet []byte) { _, _ = t.own.Write([][]byte{packet}, 0) }

func (t *test) out() error {
	bufs, sizes := [][]byte{make([]byte, headroom+2048)}, []int{0}
	for {
		if _, err := t.own.Read(bufs, sizes, headroom); err != nil {
			return err
		}
		_, _ = t.dev.Write([][]byte{bufs[0][:headroom+sizes[0]]}, headroom)
	}
}

func (t *test) close() { _ = t.own.Close() }

func (t *test) reaches(ctx context.Context, at netip.AddrPort) error {
	ctx, cancel := context.WithTimeout(ctx, testWithin)
	defer cancel()
	c, err := t.net.DialContextTCPAddrPort(ctx, at)
	if err != nil {
		return err
	}
	return c.Close()
}

// testing looks for a service that a connection reaches, and stays with it for as long as it does: each other one is news for all nodes.
func (r *Relay) testing(ctx context.Context) {
	for {
		r.mu.Lock()
		share, last := r.share, r.status.Check
		r.mu.Unlock()
		check, problem := r.look(ctx, share, last)
		if ctx.Err() != nil {
			return
		}
		r.say(func(s *wire.Status) {
			if s.Check != check && check.IsValid() {
				r.log.Info("a connection through the relay reached a service", "service", check)
			} else if s.Check.IsValid() && !check.IsValid() {
				r.log.Warn("no connection through the relay reaches a service", "problem", problem)
			}
			s.Check, s.Problem = check, problem
			if check.IsValid() && s.Connected {
				s.Worked = time.Now().UTC()
			}
		})
		next := r.o.TestFirst
		r.mu.Lock()
		if r.status.Check.IsValid() && r.status.Connected {
			next = r.o.Test
		}
		r.mu.Unlock()
		if !wait(ctx, next) {
			return
		}
	}
}

func (r *Relay) look(ctx context.Context, share wire.Share, last netip.AddrPort) (netip.AddrPort, string) {
	if !share.Subnet.IsValid() {
		return netip.AddrPort{}, "it does not know the network yet"
	}
	ports := share.CheckPorts
	if len(ports) == 0 {
		ports = share.Ports
	}
	var all []netip.AddrPort
	for _, a := range slices.SortedFunc(slices.Values(share.Services), netip.Addr.Compare) {
		for _, p := range ports {
			all = append(all, netip.AddrPortFrom(a, p))
		}
	}
	if i := slices.Index(all, last); i > 0 {
		all = append([]netip.AddrPort{last}, slices.Delete(all, i, i+1)...)
	}
	why := ""
	if len(all) > 0 {
		roundCtx, cancel := context.WithTimeout(ctx, testRound)
		for _, at := range all {
			err := r.test.reaches(roundCtx, at)
			if err == nil {
				cancel()
				return at, ""
			}
			if why == "" {
				why = "no connection reaches a service: " + at.String() + ": " + err.Error()
			}
			if roundCtx.Err() != nil {
				break
			}
		}
		cancel()
	}
	if ctx.Err() != nil {
		return netip.AddrPort{}, why
	}
	self := share.Subnet.Masked().Addr().Next()
	if probe, ok := selfProbe(self, ports, last); ok {
		err := r.test.reaches(ctx, probe)
		if err == nil {
			return probe, ""
		}
		if why == "" {
			why = "no connection reaches the relay: " + probe.String() + ": " + err.Error()
		}
		return netip.AddrPort{}, why
	}
	if why != "" {
		return netip.AddrPort{}, why
	}
	return netip.AddrPort{}, "there is no port in the share to test"
}

func selfProbe(self netip.Addr, ports []uint16, last netip.AddrPort) (netip.AddrPort, bool) {
	if last.IsValid() && last.Addr() == self && last.Port() != 53 && slices.Contains(ports, last.Port()) {
		return last, true
	}
	for _, p := range ports {
		if p != 53 {
			return netip.AddrPortFrom(self, p), true
		}
	}
	return netip.AddrPort{}, false
}
