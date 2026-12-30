package control_test

import (
	"net/netip"
	"reflect"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// What the second process makes a relay for. One that cannot be is left out, and the containers of the list go on.
func TestSharesInTheWantedList(t *testing.T) {
	const good = `{"network":"apps","subnet":"10.231.0.0/20","ports":[443,8443],"dns":"dns:5300"}`
	read := func(shares string) []control.SharedNetwork {
		t.Helper()
		l, err := control.ParseWanted([]byte(listOf(`"shares":[`+shares+`],`)), listNode)
		if err != nil {
			t.Fatal(err)
		}
		return l.Shares
	}
	want := []control.SharedNetwork{{Network: "apps", Subnet: netip.MustParsePrefix("10.231.0.0/20"), Ports: []uint16{443, 8443}, DNS: "dns:5300"}}
	if got := read(good); !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	if got := read(`{"network":"apps","subnet":"10.231.0.0/20","ports":[443],"dns":null}`); len(got) != 1 || got[0].DNS != "" {
		t.Errorf("without a DNS: %+v", got)
	}
	for _, bad := range []string{
		`1`, `{"network":"host","subnet":"10.231.0.0/20","ports":[443]}`, `{"network":"-x","subnet":"10.231.0.0/20","ports":[443]}`,
		`{"network":"apps","subnet":"10.231.0.0/20","ports":[]}`, `{"network":"apps","subnet":"10.231.0.0/20","ports":[0]}`,
		`{"network":"apps","subnet":"10.231.0.0/20","ports":[70000]}`, `{"network":"apps","subnet":"x","ports":[443]}`,
		`{"network":"apps","subnet":"0.0.0.0/0","ports":[443]}`, `{"network":"apps","subnet":"100.97.0.0/24","ports":[443]}`,
	} {
		if got := read(bad + "," + good); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v", bad, got)
		}
	}

	// Restricted ports are merged into Ports while CheckPorts stays on open-to-all ports.
	wantMerged := []control.SharedNetwork{{
		Network: "apps", Subnet: netip.MustParsePrefix("10.231.0.0/20"),
		Ports: []uint16{443, 5432}, CheckPorts: []uint16{443}, DNS: "dns:5300",
	}}
	if got := read(`{"network":"apps","subnet":"10.231.0.0/20","ports":[443],"restrictedPorts":[5432],"dns":"dns:5300"}`); !reflect.DeepEqual(got, wantMerged) {
		t.Errorf("merged: %+v", got)
	}
	// Restricted-only share (empty open ports): Ports has the restricted port, CheckPorts is nil.
	wantRestrictedOnly := []control.SharedNetwork{{
		Network: "apps", Subnet: netip.MustParsePrefix("10.231.0.0/20"),
		Ports: []uint16{5432},
	}}
	if got := read(`{"network":"apps","subnet":"10.231.0.0/20","ports":[],"restrictedPorts":[5432],"dns":null}`); !reflect.DeepEqual(got, wantRestrictedOnly) {
		t.Errorf("restricted only: %+v", got)
	}
	for _, bad := range []string{
		`{"network":"apps","subnet":"10.231.0.0/20","ports":[443],"restrictedPorts":[0]}`,
		`{"network":"apps","subnet":"10.231.0.0/20","ports":[443],"restrictedPorts":[70000]}`,
	} {
		if got := read(bad + "," + good); !reflect.DeepEqual(got, want) {
			t.Errorf("bad restricted %s: %+v", bad, got)
		}
	}
}

func TestOwnShareRestrictedPortsInPeerList(t *testing.T) {
	parse := func(restricted string) []control.Share {
		t.Helper()
		field := ""
		if restricted != "" {
			field = `,"restrictedPorts":` + restricted
		}
		key := testkit.Key("laptop")
		raw := `{"version":1,"revision":1,"network":{"cidr":"100.97.0.0/24","mtu":1280},"self":{"id":"a","address":"100.97.0.1","role":"node","publicKey":"` + key + `","endpoints":[],"allowedPorts":[],"shares":[{"network":"apps","subnet":"10.231.0.0/20","ports":[443]` + field + `,"dns":null,"users":["100.97.0.2"]}]},"peers":[]}`
		l, err := control.ParseList([]byte(raw), key)
		if err != nil {
			t.Fatal(err)
		}
		return l.Self.Shares
	}
	got := parse(`[{"port":5432,"nodes":["100.97.0.2"]}]`)
	want := []control.RestrictedPort{{Port: 5432, Nodes: []netip.Addr{netip.MustParseAddr("100.97.0.2")}}}
	if len(got) != 1 || !reflect.DeepEqual(got[0].RestrictedPorts, want) {
		t.Fatalf("valid restrictedPorts: %+v", got)
	}
	// Empty nodes is valid (port restricted and closed to everyone).
	got = parse(`[{"port":5432,"nodes":[]}]`)
	if len(got) != 1 || len(got[0].RestrictedPorts) != 1 || got[0].RestrictedPorts[0].Port != 5432 || len(got[0].RestrictedPorts[0].Nodes) != 0 {
		t.Fatalf("empty nodes: %+v", got)
	}
	// Malformed restrictedPorts skips the share fail-closed.
	for _, bad := range []string{
		`"bad"`,
		`[{"port":0,"nodes":["100.97.0.2"]}]`,
		`[{"port":70000,"nodes":["100.97.0.2"]}]`,
		`[{"port":5432,"nodes":["not-an-ip"]}]`,
		`[{"port":5432,"nodes":["::1"]}]`,
		`[{"port":5432,"nodes":[]},{"port":5432,"nodes":[]}]`,
	} {
		if shares := parse(bad); len(shares) != 0 {
			t.Errorf("malformed %s was not rejected fail-closed: %+v", bad, shares)
		}
	}
}
