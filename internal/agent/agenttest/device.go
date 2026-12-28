package agenttest

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/netip"
	"testing"

	"crypto/ecdh"
	"crypto/rand"

	"golang.zx2c4.com/wireguard/device"
)

// Phone is a plain WireGuard client with a kernel behind it: upstream's code, and nothing of the agent.
type Phone struct {
	*Host
	Key     string // public
	private []byte
	at      *Machine
	dev     *device.Device
}

// NewPhone is one that has no tunnel yet.
func (n *Internet) NewPhone(t testing.TB, name string, addr netip.Addr, wan string) *Phone {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &Phone{Host: NewHost(t, addr), Key: base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()), private: key.Bytes(), at: n.Machine(name, "", wan, true)}
}

// On connects it with the entrance, as a config of the platform says.
func (p *Phone) On(t testing.TB, entrance string, endpoint netip.AddrPort, allowed string) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(entrance)
	if err != nil {
		t.Fatal(err)
	}
	p.dev = device.NewDevice(p.TUN.Plug(), p.at, device.NewLogger(device.LogLevelSilent, ""))
	t.Cleanup(p.dev.Close)
	if err := p.dev.IpcSet(fmt.Sprintf("private_key=%s\npublic_key=%s\nendpoint=%s\nallowed_ip=%s\n", hex.EncodeToString(p.private), hex.EncodeToString(raw), endpoint, allowed)); err != nil {
		t.Fatal(err)
	}
	if err := p.dev.Up(); err != nil {
		t.Fatal(err)
	}
}

// Move takes it to another network, behind another router. It notices nothing.
func (p *Phone) Move(wan string) {
	n := p.at.net
	n.mu.Lock()
	defer n.mu.Unlock()
	p.at.wan = netip.MustParseAddr(wan)
	for at, have := range n.at {
		if have.to == p.at {
			delete(n.at, at)
		}
	}
}
