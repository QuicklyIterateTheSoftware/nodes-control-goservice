package agenttest

import (
	"math/rand/v2"
	"net"
	"sync"
	"testing"
)

var given sync.Map

// FreePort is a UDP port that is free now and stays so: it is below those that a kernel gives to whoever asks for any, as
// each sender in these tests does.
func FreePort(t testing.TB) int {
	t.Helper()
	for range 1000 {
		port := 10000 + rand.IntN(20000)
		if _, taken := given.LoadOrStore(port, true); taken {
			continue
		}
		if c, err := net.ListenUDP("udp", &net.UDPAddr{Port: port}); err == nil {
			_ = c.Close()
			return port
		}
	}
	t.Fatal("no free UDP port")
	return 0
}
