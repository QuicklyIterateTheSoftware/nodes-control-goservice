package nodes_test

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

func TestWhatAContainerTakes(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct {
		name, wanted, state string // "" is not reported
		generation          int64  // the reported one; the entry's is 2
		used                int64
		want                int64
	}{
		{"nobody took it yet", "running", "", 0, -1, 100},
		{"running, not measured", "running", "running", 2, -1, 100},
		{"running", "running", "running", 2, 30, 70},
		{"over its limit", "running", "running", 2, 130, 0},
		{"being pulled", "running", "pulling", 2, -1, 100},
		{"ended", "running", "exited", 2, -1, 0},
		{"failed", "running", "failed", 2, -1, 0},
		{"disappeared", "running", "gone", 2, -1, 0},
		{"an older one ended", "running", "exited", 1, -1, 100},
		{"an older one runs", "running", "running", 1, 40, 60},
		{"to stop, and running", "stopped", "running", 2, 40, 60},
		{"to stop, stopping", "stopped", "stopping", 2, 40, 60},
		{"stopped", "stopped", "stopped", 2, -1, 0},
		{"stopped before it was made", "stopped", "", 0, -1, 0},
		{"ending", "ended", "running", 2, 10, 90},
		{"ended for good", "ended", "", 0, -1, 0},
	} {
		row := store.ListLoadsRow{ID: "c", NodeID: "n", MemoryMb: 100, Generation: 2, Wanted: c.wanted}
		if c.state != "" {
			row.State, row.ReportedGeneration = &c.state, &c.generation
		}
		if used := c.used * mib; c.used >= 0 {
			row.MemoryUsedBytes = &used
		}
		other := row
		other.NodeID = "other"
		if got := nodes.Reserved([]store.ListLoadsRow{row, other}, "n") / mib; got != c.want {
			t.Errorf("%s: %d MiB, want %d", c.name, got, c.want)
		}
	}
}

func TestDetectedGatewaysKeepTheLimit(t *testing.T) {
	var all []store.Node
	var reported []store.ReportedAddress
	add := func(id, address, public, kind string, change func(*store.Node)) {
		inside, port := netip.MustParseAddr(address), int32(27812)
		node := store.Node{ID: id, Address: &inside, ListenPort: &port}
		if change != nil {
			change(&node)
		}
		all = append(all, node)
		reported = append(reported, store.ReportedAddress{NodeID: id, Kind: kind, Address: netip.MustParseAddr(public)})
	}
	add("recorded", "100.97.0.200", "198.51.100.200", "public", nil)
	add("not joined", "100.97.0.201", "198.51.100.201", "public", func(n *store.Node) { n.Address = nil })
	add("not reported", "100.97.0.202", "198.51.100.202", "public", func(n *store.Node) { n.ListenPort = nil })
	add("wsl", "100.97.0.203", "198.51.100.203", "public", func(n *store.Node) { n.Wsl2Nat = true })
	add("lan", "100.97.0.204", "192.168.1.5", "lan", nil)
	add("ipv6", "100.97.0.205", "2001:db8::5", "public", nil)
	for i := range 60 {
		add(fmt.Sprintf("n%02d", 60-i), fmt.Sprintf("100.97.0.%d", 60-i), fmt.Sprintf("198.51.100.%d", 60-i), "public", nil)
	}
	recorded := []store.PublicAddress{{NodeID: "recorded", Address: netip.MustParseAddr("203.0.113.1"), Port: 1}}
	got := nodes.WithDetected(recorded, all, reported)
	if len(got) != 46 || got[0] != recorded[0] {
		t.Fatalf("%d: %+v", len(got), got)
	}
	for i, a := range got[1:] {
		if a.NodeID != fmt.Sprintf("n%02d", i+1) || a.Port != 27812 {
			t.Errorf("%d: %+v", i, a)
		}
	}
}

// What is said about a wrong request shows no value: it could be a secret in the wrong place.
func TestARefusalShowsNoSecret(t *testing.T) {
	const secret = "s3cr3t"
	login := func(user, password string) *apigen.ContainerRegistryLogin {
		return &apigen.ContainerRegistryLogin{Username: user, Password: password}
	}
	good := apigen.ContainerRequest{Consumer: "tests", Image: "alpine", MemoryMb: 100}
	if err := nodes.ValidRequest(good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*apigen.ContainerRequest){
		"value":          func(r *apigen.ContainerRequest) { r.Secrets = map[string]string{"A": secret + "\x00"} },
		"name":           func(r *apigen.ContainerRequest) { r.Secrets = map[string]string{"A=" + secret: "x"} },
		"open name":      func(r *apigen.ContainerRequest) { r.Environment = map[string]string{"A=" + secret: "x"} },
		"open value":     func(r *apigen.ContainerRequest) { r.Environment = map[string]string{"A": secret + "\x00"} },
		"password":       func(r *apigen.ContainerRequest) { r.RegistryLogin = login("", secret) },
		"password's NUL": func(r *apigen.ContainerRequest) { r.RegistryLogin = login("me", secret+"\x00") },
		"image":          func(r *apigen.ContainerRequest) { r.Image = secret + " x" },
		"command":        func(r *apigen.ContainerRequest) { r.Command = []string{secret + "\x00"} },
		"user":           func(r *apigen.ContainerRequest) { r.User = secret + ":" },
		"group":          func(r *apigen.ContainerRequest) { r.Groups = []string{secret + "/"} },
		"network":        func(r *apigen.ContainerRequest) { r.Network = secret + "/" },
		"volume": func(r *apigen.ContainerRequest) {
			r.Volumes = []apigen.ContainerMount{{Name: secret + "/", Path: "/x"}}
		},
		"path of a mount": func(r *apigen.ContainerRequest) { r.Volumes = []apigen.ContainerMount{{Name: "a", Path: secret}} },
	} {
		r := good
		change(&r)
		if err := nodes.ValidRequest(r); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
