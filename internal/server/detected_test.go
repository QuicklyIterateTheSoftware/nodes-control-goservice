package server_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// A node that reports a public IPv4 address is a gateway there, without an admin.
func TestAGatewayIsDetected(t *testing.T) {
	h := atHome(t)
	hub := peers(t, h.Env, 2, "laptop")
	h.reports(4, "far", "lan 192.168.1.5, public 2001:db8::7")
	if n := get(t, h.Env, "far"); len(n.PublicAddresses) != 0 {
		t.Errorf("a public IPv6 address alone: %v", n.PublicAddresses)
	}

	// A list that somebody waits for changes.
	_, header, _ := h.Call(t, "", "GET", "/nodes/api/agent/peers", nil, h.Agent(t, testkit.ID(2), "laptop")...)
	changed := make(chan list, 1)
	go func() {
		var got list
		defer func() { changed <- got }()
		h.Must(t, "", "GET", "/nodes/api/agent/peers", nil, &got, h.Agent(t, testkit.ID(2), "laptop", "If-None-Match", header.Get("ETag"), "Prefer", "wait=5")...)
	}()
	h.reports(4, "far", "lan 192.168.1.5, public 198.51.100.77, public 2001:db8::7")
	got := <-changed
	if len(got.Peers) != 3 {
		t.Fatalf("%+v", got)
	}
	far := got.Peers[2]
	want := "[map[address:198.51.100.77 host:public.far.nodes.example.org kind:public port:27812]]"
	if far.ID != testkit.ID(4) || far.Role != "gateway" || fmt.Sprint(far.Endpoints) != want || far.Revision <= hub.Revision {
		t.Errorf("%+v", far)
	}
	if self := peers(t, h.Env, 4, "far").Self; self.Role != "gateway" || fmt.Sprint(self.Endpoints) != want {
		t.Errorf("self %+v", self)
	}
	if all := names(t, h.Env); !slices.Contains(all, "public.far public 198.51.100.77") {
		t.Errorf("names %q", all)
	}
	for name, want := range map[string]bool{"far": true, "laptop": false, "hub": false} { // of hub only an admin says so
		var n struct{ Capabilities struct{ Gateway bool } }
		if h.Must(t, "qits:agent", "GET", "/nodes/api/nodes/"+name, nil, &n); n.Capabilities.Gateway != want {
			t.Errorf("%s: the capability gateway is %v", name, n.Capabilities.Gateway)
		}
	}
	if n := get(t, h.Env, "far"); fmt.Sprint(n.PublicAddresses) != "[map[address:198.51.100.77 port:27812]]" {
		t.Errorf("node %v", n.PublicAddresses)
	}
	if asked := h.asked(2, "laptop"); strings.Contains(asked, "far") { // every node dials it already
		t.Errorf("asked %s", asked)
	}
	// The agent listens on the port that it is told, which is the one it reported.
	h.reports(4, "far", "public 198.51.100.77")
	if again := peers(t, h.Env, 2, "laptop"); again.Revision != got.Revision && fmt.Sprint(again.Peers[2]) != fmt.Sprint(far) {
		t.Errorf("%+v", again.Peers[2])
	}

	// What an admin recorded counts alone.
	h.Must(t, admin, "PUT", "/nodes/api/nodes/far/public-addresses", `{"addresses":[{"address":"203.0.113.9","port":4000}]}`, nil)
	if p := peers(t, h.Env, 2, "laptop").Peers[2]; len(p.Endpoints) != 1 || p.Endpoints[0]["address"] != "203.0.113.9" || p.Endpoints[0]["port"] != 4000.0 {
		t.Errorf("recorded: %+v", p.Endpoints)
	}
	h.Must(t, admin, "PUT", "/nodes/api/nodes/far/public-addresses", `{"addresses":[]}`, nil)
	if p := peers(t, h.Env, 2, "laptop").Peers[2]; fmt.Sprint(p.Endpoints) != want {
		t.Errorf("without a record: %+v", p.Endpoints)
	}
	h.reports(4, "far", "lan 192.168.1.5")
	if p := peers(t, h.Env, 2, "laptop").Peers[2]; p.Role != "node" || len(p.Endpoints) != 0 {
		t.Errorf("without the address: %+v", p)
	}
}
