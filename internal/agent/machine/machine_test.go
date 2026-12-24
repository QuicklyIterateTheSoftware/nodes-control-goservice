package machine

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

var network = netip.MustParsePrefix("100.97.0.0/24")

func TestWhichAddressesAreReported(t *testing.T) {
	a := netip.MustParseAddr
	got := pick([]candidate{
		{"enp3s0", 1, a("192.168.1.20"), 0}, {"enp3s0", 1, a("2a01:4f8:c17:1::20"), 0x80}, {"enp3s0", 1, a("2a01:4f8:c17:1::99"), 0x01},
		{"enp3s0", 1, a("fe80::1"), 0x80}, {"enp3s0", 1, a("192.168.1.20"), 0}, {"enp3s0", 1, a("fd00::5"), 0}, {"wwan0", 1, a("100.64.3.4"), 0},
		{"docker0", 1, a("172.17.0.1"), 0}, {"br-0123456789ab", 1, a("172.18.0.1"), 0}, {"veth12", 1, a("172.18.0.9"), 0}, {"br-lan", 1, a("10.0.0.1"), 0},
		{"wg0", 65534, a("10.9.0.1"), 0}, {"sit0", 776, a("192.0.2.1"), 0}, {"nodes0", 65534, a("100.97.0.3"), 0}, {"eth9", 1, a("100.97.0.7"), 0},
	}, network)
	want := "[{10.0.0.1 br-lan lan} {192.168.1.20 enp3s0 lan} {2a01:4f8:c17:1::20 enp3s0 public} {fd00::5 enp3s0 lan} {100.64.3.4 wwan0 other}]"
	if fmt.Sprint(got) != want {
		t.Errorf("%v", got)
	}
	var many []candidate
	for i := range 50 {
		many = append(many, candidate{"e", 1, netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}), 0})
	}
	if n := len(pick(many, network)); n != maxAddresses {
		t.Errorf("%d addresses", n)
	}
	Addresses(network) // of this machine: no crash
	file := filepath.Join(t.TempDir(), "if_inet6")
	_ = os.WriteFile(file, []byte("2a0104f80c1700010000000000000099 02 40 00 01   enp3s0\n"), 0o600)
	if f := ipv6Flags(file); f[a("2a01:4f8:c17:1::99")] != 1 {
		t.Errorf("%v", f)
	}
}

func TestWSL2IsRecognised(t *testing.T) {
	if !wsl2("6.6.87.2-microsoft-standard-WSL2") || !wsl2("5.10.16.3-Microsoft") || wsl2("6.8.0-45-generic") {
		t.Error("the wrong ones")
	}
}

func TestAnotherUseOfTheNetworkIsRefused(t *testing.T) {
	const head = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n"
	row := func(name, to, mask string) string {
		return name + "\t" + to + "\t00000000\t0001\t0\t0\t0\t" + mask + "\t0\t0\t0\n"
	}
	fine := head + row("eth0", "00000000", "00000000") + row("tailscale0", "00004064", "0000C0FF") + row("eth0", "0001A8C0", "00FFFFFF") + row("nodes0", "00006164", "00FFFFFF")
	if err := freeOfRoutes(fine, network); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{row("wg0", "00006164", "00FFFFFF"), row("wg0", "05006164", "FFFFFFFF")} {
		if freeOfRoutes(fine+bad, network) == nil {
			t.Errorf("%q is no reason to refuse", bad)
		}
	}
}

func TestTheMemoryLimitOfTheCgroup(t *testing.T) {
	root := t.TempDir()
	put := func(name, content string) {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700)
		_ = os.WriteFile(filepath.Join(root, name), []byte(content), 0o600)
	}
	put("system.slice/nodes-agent.service/memory.max", "134217728\n")
	put("system.slice/memory.max", "max\n")
	if n := memoryLimit(root, "0::/system.slice/nodes-agent.service\n"); n != 128<<20 {
		t.Error(n)
	}
	if n := memoryLimit(root, "0::/system.slice\n"); n != 0 {
		t.Error(n)
	}
	put("memory.max", "67108864") // a container sees its own limit at the root
	if n := memoryLimit(root, "0::/\n"); n != 64<<20 {
		t.Error(n)
	}
}
