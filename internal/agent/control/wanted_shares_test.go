package control_test

import (
	"net/netip"
	"reflect"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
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
}
