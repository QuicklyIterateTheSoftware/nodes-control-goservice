package nodes_test

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

// uses is a side of a conflict in one line: "kind subnet name: nodes".
func uses(u apigen.SubnetUse) string {
	out := u.Kind.String() + " " + u.Subnet
	if u.Name != nil {
		out += " " + *u.Name
	}
	var targets []string
	for _, n := range u.Nodes {
		targets = append(targets, n.Target)
	}
	if targets != nil {
		out += ": " + strings.Join(targets, ",")
	}
	return out
}

func lines(all []apigen.SubnetConflict) (out []string) {
	for _, c := range all {
		out = append(out, uses(c.First)+" | "+uses(c.Second))
	}
	return out
}

func subnet(raw string) netip.Prefix { return netip.MustParsePrefix(raw) }

func bridge(name string, subnets ...string) apigen.DockerNetwork {
	return apigen.DockerNetwork{Name: name, Driver: "bridge", Scope: "local", Subnets: subnets}
}

func overlay(name string, subnets ...string) apigen.DockerNetwork {
	return apigen.DockerNetwork{Name: name, Driver: "overlay", Scope: "swarm", Subnets: subnets}
}

func eth(raw string) apigen.LocalNetwork {
	return apigen.LocalNetwork{Interface: "eth0", Subnet: raw}
}

func TestSubnetConflicts(t *testing.T) {
	docker0 := bridge("bridge", "172.17.0.0/16")
	// platform and worker are in the swarm s1 with Docker's default, in which qits-private has a fixed subnet.
	s1 := nodes.SwarmRange{ID: "s1", Subnets: []netip.Prefix{subnet("10.0.0.0/8")}}
	platform := nodes.Node("platform", "s1", []apigen.DockerNetwork{docker0, overlay("ingress", "10.0.0.0/24"), overlay("qits-private", "10.231.0.0/20")}, eth("203.0.113.0/24"))
	worker := nodes.Node("worker", "s1", []apigen.DockerNetwork{docker0, overlay("qits-private", "10.231.0.0/20")}, eth("192.168.1.0/24"))
	single := func(networks ...apigen.DockerNetwork) nodes.SubnetNode {
		return nodes.Node("single", "", append([]apigen.DockerNetwork{docker0, bridge("host"), bridge("v6", "fd00::/64")}, networks...), eth("192.168.188.0/24"))
	}
	for _, c := range []struct {
		what string
		m    nodes.SubnetMap
		want []string
	}{
		{"nothing", nodes.Subnets(nil), nil},
		{"one swarm beside a single node: docker0 is the same everywhere", nodes.Subnets([]nodes.SwarmRange{s1}, platform, worker, single()), nil},
		{"two single nodes with the same networks", nodes.Subnets(nil, single(bridge("app", "10.0.1.0/24")), nodes.Node("other", "", []apigen.DockerNetwork{bridge("app", "10.0.1.0/24")})), nil},
		{"two swarms with the default range", nodes.Subnets([]nodes.SwarmRange{{ID: "s2", Subnets: s1.Subnets}, s1}, platform, worker,
			nodes.Node("laptop", "s2", []apigen.DockerNetwork{docker0, overlay("ingress", "10.0.0.0/24")})),
			[]string{"swarm 10.0.0.0/8 s1: platform,worker | swarm 10.0.0.0/8 s2: laptop"}},
		{"another swarm in the fixed network of the first", nodes.Subnets([]nodes.SwarmRange{s1, {ID: "s2", Subnets: []netip.Prefix{subnet("10.231.8.0/21")}}}, platform, worker, nodes.Node("laptop", "s2", nil)),
			[]string{"swarm 10.0.0.0/8 s1: platform,worker | swarm 10.231.8.0/21 s2: laptop"}},
		{"the network of a swarm outside of its range, seen by two of its nodes", nodes.Subnets([]nodes.SwarmRange{{ID: "s1", Subnets: []netip.Prefix{subnet("10.0.0.0/16")}}, {ID: "s2", Subnets: []netip.Prefix{subnet("10.231.8.0/21")}}},
			worker, platform, nodes.Node("laptop", "s2", nil)),
			[]string{"swarm 10.231.8.0/21 s2: laptop | network 10.231.0.0/20 qits-private: platform,worker"}},
		{"a network that is larger than the range of its swarm", nodes.Subnets([]nodes.SwarmRange{{ID: "s1", Subnets: []netip.Prefix{subnet("10.231.0.0/24")}}, {ID: "s2", Subnets: []netip.Prefix{subnet("10.231.8.0/21")}}},
			platform, nodes.Node("laptop", "s2", nil)),
			[]string{"swarm 10.231.8.0/21 s2: laptop | network 10.231.0.0/20 qits-private: platform"}},
		{"a Docker network outside of the swarm", nodes.Subnets([]nodes.SwarmRange{s1}, platform, single(bridge("app", "172.30.0.0/16", "10.9.0.0/24"))),
			[]string{"swarm 10.0.0.0/8 s1: platform | network 10.9.0.0/24 app: single"}},
		{"a Docker network of a node in the swarm", nodes.Subnets([]nodes.SwarmRange{s1}, nodes.Node("platform", "s1", []apigen.DockerNetwork{bridge("app", "10.9.0.0/24")})), nil},
		{"the local network of a node in the swarm, and of another", nodes.Subnets([]nodes.SwarmRange{s1}, nodes.Node("platform", "s1", nil, eth("10.1.0.0/24")), nodes.Node("other", "", nil, eth("10.2.0.0/24"))),
			[]string{"swarm 10.0.0.0/8 s1: platform | local-network 10.2.0.0/24 eth0: other", "swarm 10.0.0.0/8 s1: platform | local-network 10.1.0.0/24 eth0: platform"}},
		{"both VPNs", nodes.Subnets([]nodes.SwarmRange{{ID: "s1", Subnets: []netip.Prefix{subnet("100.96.0.0/15")}}}, platform),
			[]string{"swarm 100.96.0.0/15 s1: platform | vpn 100.97.0.0/24 nodes", "swarm 100.96.0.0/15 s1: platform | vpn 100.96.0.0/24 qits-network-access"}},
		{"two ranges of one swarm", nodes.Subnets([]nodes.SwarmRange{{ID: "s1", Subnets: []netip.Prefix{subnet("10.0.0.0/16"), subnet("192.168.0.0/16")}}}, single(), nodes.Node("a", "s1", nil)),
			[]string{"swarm 192.168.0.0/16 s1: a | local-network 192.168.188.0/24 eth0: single"}},
		{"a switch into a swarm, beside another switch and its own bridge", nodes.Subnets([]nodes.SwarmRange{s1}, platform, single(), nodes.Node("beta", "", nil)).
			Opening("single", "172.17.0.0/20").Opening("beta", "172.17.8.0/21").Opening("beta", "10.231.0.0/20"),
			[]string{"swarm 10.0.0.0/8 s1: platform | new-swarm 10.231.0.0/20: beta", "new-swarm 172.17.8.0/21: beta | new-swarm 172.17.0.0/20: single",
				"new-swarm 172.17.8.0/21: beta | network 172.17.0.0/16 bridge: platform", "new-swarm 172.17.8.0/21: beta | network 172.17.0.0/16 bridge: single",
				"new-swarm 172.17.0.0/20: single | network 172.17.0.0/16 bridge: platform", "new-swarm 172.17.0.0/20: single | network 172.17.0.0/16 bridge: single"}},
		{"the networks that a switch has made already", nodes.Subnets(nil, single(overlay("ingress", "172.16.0.0/24"))).Opening("single", "172.16.0.0/20"), nil},
	} {
		if got := lines(c.m.Conflicts()); !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got  %s\n want %s", c.what, strings.Join(got, "\n      "), strings.Join(c.want, "\n      "))
		}
		if len(c.m.Conflicts()) == 0 && c.m.Conflicts() == nil {
			t.Errorf("%s: null instead of []", c.what)
		}
	}
}

func TestConflictsOfASetting(t *testing.T) {
	m := nodes.Subnets([]nodes.SwarmRange{{ID: "s1", Subnets: []netip.Prefix{subnet("10.0.0.0/8")}}},
		nodes.Node("platform", "s1", []apigen.DockerNetwork{overlay("qits-private", "10.231.0.0/20")}, eth("192.168.1.0/24")),
		nodes.Node("beta", "", []apigen.DockerNetwork{bridge("bridge", "172.17.0.0/16")}, eth("192.168.188.0/24")),
		nodes.Node("gamma", "", nil)).Opening("beta", "172.20.0.0/20").Opening("gamma", "172.21.0.0/20")
	for raw, want := range map[string][]string{
		"172.16.0.0/20":  nil,
		"172.20.0.0/20":  nil, // its own switch
		"172.21.15.0/24": {"setting 172.21.15.0/24: beta | new-swarm 172.21.0.0/20: gamma"},
		"172.17.4.0/22":  {"setting 172.17.4.0/22: beta | network 172.17.0.0/16 bridge: beta"},
		"10.231.0.0/20":  {"setting 10.231.0.0/20: beta | swarm 10.0.0.0/8 s1: platform"},
		"192.168.0.0/16": {"setting 192.168.0.0/16: beta | local-network 192.168.188.0/24 eth0: beta", "setting 192.168.0.0/16: beta | local-network 192.168.1.0/24 eth0: platform"},
		"100.97.0.0/20":  {"setting 100.97.0.0/20: beta | vpn 100.97.0.0/24 nodes"},
	} {
		if got := lines(m.ConflictsOf("beta", subnet(raw))); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", raw, got, want)
		}
	}
}

func TestTheSuggestedSubnet(t *testing.T) {
	full := []string{}
	for _, third := range []string{"0", "16", "32", "48", "64", "80", "96", "112", "128", "144", "160", "176", "192", "208", "224"} {
		full = append(full, "172.16."+third+".0/24")
	}
	for _, c := range []struct {
		what string
		m    nodes.SubnetMap
		want string
	}{
		{"nothing is known", nodes.Subnets(nil), "172.16.0.0/20"},
		{"the default range", nodes.Subnets([]nodes.SwarmRange{{ID: "s1", Subnets: []netip.Prefix{subnet("10.0.0.0/8")}}}, nodes.Node("a", "s1", []apigen.DockerNetwork{bridge("bridge", "172.17.0.0/16")})), "172.16.0.0/20"},
		{"a swarm has the first", nodes.Subnets([]nodes.SwarmRange{{ID: "s1", Subnets: []netip.Prefix{subnet("172.16.0.0/20")}}}, nodes.Node("a", "s1", nil)), "172.16.16.0/20"},
		{"a switch, a setting, a bridge and a local network", nodes.Subnets(nil, nodes.Node("a", "", []apigen.DockerNetwork{bridge("app", "172.16.33.0/24")}, eth("172.16.48.0/22"))).
			Opening("a", "172.16.0.0/20").Setting("172.16.16.0/20"), "172.16.64.0/20"},
		{"only the last is free", nodes.Subnets(nil, nodes.Node("a", "", []apigen.DockerNetwork{bridge("app", full...)})), "172.16.240.0/20"},
		{"none is free", nodes.Subnets(nil, nodes.Node("a", "", nil, eth("172.16.0.0/12"))), ""},
	} {
		got := c.m.Suggested()
		if c.want == "" && got != nil || c.want != "" && (got == nil || got.Subnet != c.want || got.NetworkSize != 24) {
			t.Errorf("%s: %+v, want %q", c.what, got, c.want)
		}
	}
}

func TestSwarmSubnetForm(t *testing.T) {
	size := func(n int32) *int32 { return &n }
	for _, c := range []struct {
		raw  string
		size *int32
		want int32 // 0: refused
	}{
		{"172.16.0.0/20", nil, 24}, {"10.0.0.0/8", size(9), 9}, {"192.168.0.0/16", size(29), 29}, {"100.64.0.0/10", nil, 24}, {"172.16.0.0/28", size(29), 29},
		{"172.16.0.1/20", nil, 0}, {"172.16.0.0", nil, 0}, {"172.16.0.0/020", nil, 0}, {"", nil, 0}, {"fd00::/64", size(80), 0}, {"::ffff:10.0.0.0/104", size(110), 0},
		{"8.8.0.0/16", nil, 0}, {"10.0.0.0/7", nil, 0}, {"0.0.0.0/0", nil, 0}, {"172.32.0.0/16", nil, 0}, {"100.128.0.0/16", nil, 0},
		{"172.16.0.0/24", nil, 0}, {"172.16.0.0/20", size(20), 0}, {"172.16.0.0/20", size(30), 0}, {"172.16.0.0/20", size(0), 0}, {"172.16.0.0/29", size(29), 0},
	} {
		p, got, err := nodes.SwarmSubnet(c.raw, c.size)
		if got != c.want || (err == nil) != (c.want > 0) || err == nil && p.String() != c.raw {
			t.Errorf("%q %v: %s %d %v", c.raw, c.size, p, got, err)
		}
	}
}
