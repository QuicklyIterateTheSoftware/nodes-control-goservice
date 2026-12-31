package nodes_test

import (
	"encoding/json"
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
	limit := func(mb int32) *int32 { return &mb }
	for _, c := range []struct {
		limit               *int32
		name, wanted, state string // "" is not reported
		generation          int64  // the reported one; the entry's is 2
		used                int64
		want                int64
	}{
		{nil, "nobody took it yet", "running", "", 0, -1, 100},
		{nil, "running, not measured", "running", "running", 2, -1, 100},
		{nil, "running", "running", "running", 2, 30, 100},
		{nil, "over its limit", "running", "running", 2, 130, 100},
		{nil, "being pulled", "running", "pulling", 2, -1, 100},
		{nil, "ended", "running", "exited", 2, -1, 0},
		{nil, "failed", "running", "failed", 2, -1, 0},
		{nil, "disappeared", "running", "gone", 2, -1, 0},
		{nil, "an older one ended", "running", "exited", 1, -1, 100},
		{nil, "an older one runs", "running", "running", 1, 40, 100},
		{nil, "to stop, and running", "stopped", "running", 2, 40, 100},
		{nil, "to stop, stopping", "stopped", "stopping", 2, 40, 100},
		{nil, "stopped", "stopped", "stopped", 2, -1, 0},
		{nil, "stopped before it was made", "stopped", "", 0, -1, 0},
		{nil, "ending", "ended", "running", 2, 10, 100},
		{nil, "ended for good", "ended", "", 0, -1, 0},
		{limit(300), "a larger limit is still there", "running", "running", 2, 30, 300},
		{limit(100), "the lower one is in force", "running", "running", 2, 30, 100},
		{limit(50), "a raise that is not in force", "running", "running", 2, 30, 100},
		{limit(300), "a larger older one runs", "running", "running", 1, 30, 300},
		{limit(300), "to stop, with a larger limit", "stopped", "running", 2, 30, 300},
		{limit(300), "a larger one that ended", "running", "exited", 2, 30, 0},
	} {
		row := store.ListLoadsRow{ID: "c", NodeID: "n", MemoryMb: 100, Generation: 2, Wanted: c.wanted, LimitMb: c.limit}
		if c.state != "" {
			row.State, row.ReportedGeneration = &c.state, &c.generation
		}
		if used := c.used * mib; c.used >= 0 {
			row.MemoryUsedBytes = &used
		}
		other := row
		other.NodeID = "other"
		if got := nodes.Limits([]store.ListLoadsRow{row, other}, "n") / mib; got != c.want {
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
	port1 := int32(1)
	recorded := []store.PublicAddress{{NodeID: "recorded", Address: netip.MustParseAddr("203.0.113.1"), Port: &port1}}
	got := nodes.WithDetected(recorded, all, reported)
	if len(got) != 46 || got[0] != recorded[0] {
		t.Fatalf("%d: %+v", len(got), got)
	}
	for i, a := range got[1:] {
		if a.NodeID != fmt.Sprintf("n%02d", i+1) || a.Port == nil || *a.Port != 27812 {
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
		"sharedVolume": func(r *apigen.ContainerRequest) {
			r.SharedVolumes = []apigen.ContainerMount{{Name: secret, Path: "/x"}}
		},
		"source": func(r *apigen.ContainerRequest) {
			r.Directories = []apigen.ContainerDirectory{{Source: secret, Path: "/x"}}
		},
		"path of a directory": func(r *apigen.ContainerRequest) {
			r.Directories = []apigen.ContainerDirectory{{Source: "/srv/qits", Path: secret}}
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

// The same of a request for a service, whose secret files have contents too.
func TestARefusalOfAServiceShowsNoSecret(t *testing.T) {
	const secret = "s3cr3t"
	one, five := int32(1), int32(5)
	good := apigen.ServiceRequest{Consumer: "tests", Swarm: "alpha", Name: "example", Deployment: "d1", Replicas: &one, Image: "alpine",
		Project: "qits", Component: "example",
		Networks: []apigen.ServiceNetwork{{Name: "net", Aliases: []string{"a"}, Create: &apigen.ServiceNetworkCreate{Subnet: "10.231.0.0/20"}}},
		Dns:      &apigen.ServiceDns{Resolver: &apigen.ServiceResolver{Service: "dns", Network: "net"}}, Ports: []apigen.ServicePort{{Target: 80, Published: &five}},
		Directories: []apigen.ServiceDirectory{{Name: "data", Path: "/data"}}, Binds: []apigen.ServiceBind{{Source: "/", Path: "/host"}},
		SecretFiles: []apigen.ServiceSecretFile{{Secret: "key-1", Path: "tls.key", Content: secret, Labels: map[string]string{"app": "x"}}}, Health: &apigen.ServiceHealth{Command: "true"},
		Capabilities: []string{"NET_ADMIN"}, Sysctls: map[string]string{"net.ipv4.ip_forward": "1"}}
	if err := nodes.ValidService(good); err != nil {
		t.Fatal(err)
	}
	file := func(change func(*apigen.ServiceSecretFile)) func(*apigen.ServiceRequest) {
		return func(r *apigen.ServiceRequest) {
			f := r.SecretFiles[0]
			change(&f)
			r.SecretFiles = []apigen.ServiceSecretFile{f}
		}
	}
	for name, change := range map[string]func(*apigen.ServiceRequest){
		"no replicas":   func(r *apigen.ServiceRequest) { r.Replicas = nil },
		"no deployment": func(r *apigen.ServiceRequest) { r.Deployment = "" },
		"name":          func(r *apigen.ServiceRequest) { r.Name = secret + "/" },
		"value":         func(r *apigen.ServiceRequest) { r.Secrets = map[string]string{"A": secret + "\x00"} },
		"twice": func(r *apigen.ServiceRequest) {
			r.Secrets, r.Environment = map[string]string{"A": secret}, map[string]string{"A": secret}
		},
		"label":        func(r *apigen.ServiceRequest) { r.Labels = map[string]string{"A=" + secret: "x"} },
		"own label":    func(r *apigen.ServiceRequest) { r.ContainerLabels = map[string]string{"qits.nodes.id": secret} },
		"capability":   func(r *apigen.ServiceRequest) { r.Capabilities = []string{secret} },
		"sysctl":       func(r *apigen.ServiceRequest) { r.Sysctls = map[string]string{"a": secret + "\x00"} },
		"host network": func(r *apigen.ServiceRequest) { r.Networks = []apigen.ServiceNetwork{{Name: "host"}} },
		"alias": func(r *apigen.ServiceRequest) {
			r.Networks = []apigen.ServiceNetwork{{Name: "n", Aliases: []string{secret + "/"}}}
		},
		"subnet": func(r *apigen.ServiceRequest) {
			r.Networks = []apigen.ServiceNetwork{{Name: "n", Create: &apigen.ServiceNetworkCreate{Subnet: secret}}}
		},
		"subnet's host": func(r *apigen.ServiceRequest) {
			r.Networks = []apigen.ServiceNetwork{{Name: "n", Create: &apigen.ServiceNetworkCreate{Subnet: "10.0.0.1/8"}}}
		},
		"empty dns":       func(r *apigen.ServiceRequest) { r.Dns = &apigen.ServiceDns{} },
		"server":          func(r *apigen.ServiceRequest) { r.Dns = &apigen.ServiceDns{Servers: []string{secret}} },
		"port twice":      func(r *apigen.ServiceRequest) { r.Ports = append(r.Ports, r.Ports[0]) },
		"volume":          func(r *apigen.ServiceRequest) { r.Volumes = []apigen.ServiceVolume{{Name: "nodes-x", Path: "/x"}} },
		"path twice":      func(r *apigen.ServiceRequest) { r.Binds = []apigen.ServiceBind{{Source: "/x", Path: "/data"}} },
		"bind":            func(r *apigen.ServiceRequest) { r.Binds = []apigen.ServiceBind{{Source: secret, Path: "/x"}} },
		"secret's name":   file(func(f *apigen.ServiceSecretFile) { f.Secret = secret + "\n" }),
		"path out":        file(func(f *apigen.ServiceSecretFile) { f.Path = "../" + secret }),
		"secret's label":  file(func(f *apigen.ServiceSecretFile) { f.Labels = map[string]string{"a=" + secret: "x"} }),
		"dot":             func(r *apigen.ServiceRequest) { r.Name = "a.b" },
		"dash at the end": func(r *apigen.ServiceRequest) { r.Name = "a-" },
		"64 characters":   func(r *apigen.ServiceRequest) { r.Name = strings.Repeat("a", 64) },
		"owner":           file(func(f *apigen.ServiceSecretFile) { f.Uid = secret }),
		"two contents": func(r *apigen.ServiceRequest) {
			r.SecretFiles = append(r.SecretFiles, apigen.ServiceSecretFile{Secret: "key-1", Path: "b", Content: secret + "2"})
		},
		"health": func(r *apigen.ServiceRequest) { r.Health = &apigen.ServiceHealth{Command: secret + "\x00"} },
		"volatile": func(r *apigen.ServiceRequest) {
			r.Volatile = &apigen.ServiceVolatile{Environment: []string{"A=" + secret}}
		},
		"registry login": func(r *apigen.ServiceRequest) { r.RegistryLogin = &apigen.ContainerRegistryLogin{Password: secret} },
	} {
		r := good
		change(&r)
		if err := nodes.ValidService(r); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A request from before directories, tmpfs, swap and the process sandbox is known again: its mark is an HMAC of this JSON.
func TestDirectoriesLeaveOldMarksAlone(t *testing.T) {
	r := apigen.ContainerRequest{Consumer: "tests", Image: "alpine", MemoryMb: 100}
	for _, none := range [][]apigen.ContainerDirectory{nil, {}} {
		r.Directories, r.Tmpfs, r.SwapMb, r.ProcessSandbox = none, nil, nil, nil
		if raw, err := json.Marshal(r); err != nil || string(raw) != `{"consumer":"tests","memoryMb":100,"image":"alpine"}` {
			t.Errorf("%v %s", err, raw)
		}
	}
}

func TestDockerVolumesAreRefused(t *testing.T) {
	baseContainer := apigen.ContainerRequest{Consumer: "tests", Image: "alpine", MemoryMb: 100}
	if err := nodes.ValidRequest(baseContainer); err != nil {
		t.Fatalf("clean container request refused: %v", err)
	}
	withVol := baseContainer
	withVol.Volumes = []apigen.ContainerMount{{Name: "work", Path: "/work"}}
	if err := nodes.ValidRequest(withVol); err == nil || !strings.Contains(err.Error(), "/srv/<project>/<component>/<name>") {
		t.Errorf("container volumes = %v, want managed directories refusal", err)
	}
	withShared := baseContainer
	withShared.SharedVolumes = []apigen.ContainerMount{{Name: "qits_m2", Path: "/m2"}}
	if err := nodes.ValidRequest(withShared); err == nil || !strings.Contains(err.Error(), "/srv/<project>/<component>/<name>") {
		t.Errorf("container sharedVolumes = %v, want managed directories refusal", err)
	}

	one := int32(1)
	baseService := apigen.ServiceRequest{Consumer: "tests", Swarm: "alpha", Name: "example", Deployment: "d1", Replicas: &one, Image: "alpine"}
	if err := nodes.ValidService(baseService); err != nil {
		t.Fatalf("clean service request refused: %v", err)
	}
	svcWithVol := baseService
	svcWithVol.Volumes = []apigen.ServiceVolume{{Name: "data", Path: "/data"}}
	if err := nodes.ValidService(svcWithVol); err == nil || !strings.Contains(err.Error(), "/srv/<project>/<component>/<name>") {
		t.Errorf("service volumes = %v, want managed directories refusal", err)
	}
}
