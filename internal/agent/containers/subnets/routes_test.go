package subnets

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const header = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT                                                       \n"

// table writes rows of a /proc/net/route as the kernel does, each with "interface destination gateway flags metric mask".
func table(rows ...string) string {
	out := header
	for _, row := range rows {
		f := strings.Fields(row)
		out += f[0] + "\t" + f[1] + "\t" + f[2] + "\t" + f[3] + "\t0\t0\t" + f[4] + "\t" + f[5] + "\t0\t0\t0" + strings.Repeat(" ", 30) + "\n"
	}
	return out
}

func TestTheLocalNetworks(t *testing.T) {
	docker := map[netip.Prefix]bool{netip.MustParsePrefix("172.17.0.0/16"): true, netip.MustParsePrefix("172.20.0.0/16"): true}
	for name, c := range map[string]struct {
		text string
		want []string
	}{
		"a laptop with a cable, wlan and docker": {table("wlan0 00000000 01BCA8C0 0003 600 00000000", "docker0 000011AC 00000000 0001 0 0000FFFF", "br-0123456789ab 000012AC 00000000 0001 0 0000FFFF",
			"nodes0 00006164 00000000 0001 0 00FFFFFF", "wlan0 00BCA8C0 00000000 0001 600 00FFFFFF", "wlan0 00BCA8C0 00000000 0001 700 00FFFFFF", "eth0 00BCA8C0 00000000 0001 100 00FFFFFF",
			"virbr0 007AA8C0 00000000 0001 0 00FFFFFF", "wlan0 0000FEA9 00000000 0001 1000 0000FFFF", "vethab12 000012AC 00000000 0001 0 0000FFFF"),
			[]string{"eth0 192.168.188.0/24", "virbr0 192.168.122.0/24", "wlan0 192.168.188.0/24"}},
		"a Hetzner host": {table("eth0 00000000 01011FAC 0003 100 00000000", "eth0 01011FAC 00000000 0005 100 FFFFFFFF", "eth0 FEA9FEA9 01011FAC 0007 100 FFFFFFFF", "enp7s0 0000000A 0100000A 0003 0 0000FFFF",
			"enp7s0 0100000A 00000000 0005 0 FFFFFFFF", "docker_gwbridge 000012AC 00000000 0001 0 0000FFFF"),
			[]string{"enp7s0 10.0.0.1/32", "eth0 172.31.1.1/32"}},
		"WSL2":                        {table("eth0 00000000 0130A8C0 0003 0 00000000", "eth0 0030A8C0 00000000 0001 0 00F0FFFF", "loopback0 9849FEA9 00000000 0001 0 FCFFFFFF"), []string{"eth0 192.168.48.0/20"}},
		"the VPN of before":           {table("qits0 0000E70A 00000000 0001 0 00F0FFFF", "qits0 00006064 00000000 0001 0 00FFFFFF", "eth0 00000A0A 00000000 0001 0 00FFFFFF"), []string{"eth0 10.10.0.0/24"}},
		"a bridge with its own name":  {table("shop 000014AC 00000000 0001 0 0000FFFF", "other 000015AC 00000000 0001 0 0000FFFF"), []string{"other 172.21.0.0/16"}},
		"what is down or refused":     {table("eth0 00000A0A 00000000 0000 0 00FFFFFF", "* 00000B0A 00000000 0201 0 00FFFFFF", "lo 0000007F 00000000 0001 0 000000FF"), []string{}},
		"no network":                  {header, []string{}},
		"nothing":                     {"", nil},
		"another file":                {"a b c d e f g h\n", nil},
		"a row that ends":             {header + "eth0\t0030A8C0\t000\n", nil},
		"an address that is none":     {table("eth0 0030A8C 00000000 0001 0 00F0FFFF"), nil},
		"a mask with a hole":          {table("eth0 0030A8C0 00000000 0001 0 00FF00FF"), nil},
		"flags that are none":         {table("eth0 0030A8C0 00000000 zz 0 00F0FFFF"), nil},
		"more than a report can have": {table(many(control.MaxLocalNetworks + 1)...), nil},
	} {
		got, err := localNetworks(c.text, docker)
		if (c.want == nil) != (err != nil) || (got == nil) != (err != nil) {
			t.Errorf("%s: %v, %v", name, got, err)
			continue
		}
		all := []string{}
		for _, n := range got {
			all = append(all, n.Interface+" "+n.Subnet)
		}
		if c.want != nil && !slices.Equal(all, c.want) {
			t.Errorf("%s: %q", name, all)
		}
	}
}

func many(n int) (rows []string) {
	for i := range n {
		const digits = "0123456789ABCDEF"
		rows = append(rows, "eth0 00"+string([]byte{digits[i>>4&15], digits[i&15], digits[i>>12&15], digits[i>>8&15]})+"0A 00000000 0001 0 00FFFFFF")
	}
	return rows
}
