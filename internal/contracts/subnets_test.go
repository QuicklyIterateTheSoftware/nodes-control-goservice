package contracts_test

import (
	"maps"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	subnetsPath = "/nodes/api/subnets"
	otherSwarm  = "nw7k9m3c7r5b8n4d6f0ghw2x5"
	freeSubnet  = "172.16.0.0/20"
)

func dockerNetwork(name, driver, scope string, subnets ...any) any {
	return map[string]any{"name": name, "driver": driver, "scope": scope, "subnets": append([]any{}, subnets...)}
}

// using has the second process of a node's agent report. more changes the fields of the report that are not of its subnets, and
// subnets those that are; nil is an agent from before.
func (p *platform) using(t *testing.T, node int, name string, more, subnets map[string]any) {
	t.Helper()
	body := map[string]any{
		"agentVersion": testkit.AgentVersion, "sealingKey": testkit.Key("a sealing key of " + name), "revision": 0,
		"docker":     map[string]any{"version": "29.1", "swarm": "none", "kvm": false, "architecture": "amd64", "swarmNodeId": nil},
		"containers": []any{}, "volumes": []any{}, "directories": true, "volumeNames": []any{}, "taskContainers": []any{}, "swarm": nil,
	}
	maps.Copy(body, more)
	if subnets != nil {
		all := map[string]any{"swarmState": "inactive", "swarmRange": nil, "newSwarm": nil,
			"networks":      []any{dockerNetwork("bridge", "bridge", "local", "172.17.0.0/16"), dockerNetwork("host", "host", "local"), dockerNetwork("none", "null", "local")},
			"localNetworks": []any{map[string]any{"interface": "eth0", "subnet": "192.168.1.0/24"}}}
		maps.Copy(all, subnets)
		body["subnets"] = all
	}
	p.Must(t, "", "PUT", wantedPath, body, nil, p.Agent(t, testkit.ID(node), name)...)
}

// managing has a node report as the only manager of a swarm.
func (p *platform) managing(t *testing.T, node int, name, swarm, machine, subnet string, more map[string]any) {
	t.Helper()
	subnets := map[string]any{"swarmState": "active", "swarmRange": map[string]any{"subnets": []any{subnet}, "networkSize": 24},
		"networks": []any{dockerNetwork("bridge", "bridge", "local", "172.17.0.0/16"), dockerNetwork("docker_gwbridge", "bridge", "local", "172.18.0.0/16")}}
	maps.Copy(subnets, more)
	p.using(t, node, name, map[string]any{
		"docker": map[string]any{"version": "29.1", "swarm": "manager", "kvm": false, "architecture": "amd64", "swarmNodeId": machine},
		"swarm": map[string]any{"id": swarm, "managers": 1, "upstreamDns": []any{"192.0.2.53"}, "revision": 0, "unmanaged": []any{}, "services": []any{},
			"nodes": []any{map[string]any{"id": machine, "hostname": name + ".example.org", "role": "manager", "state": "ready", "availability": "active"}}},
	}, subnets)
}

// subnetStates are the provider states of the subnets. platform manages a swarm with Docker's default range, laptop has Docker and is in no
// swarm, and spare has not joined.
func subnetStates(t *testing.T, e *platform, network func()) map[string]func() map[string]any {
	both := func() {
		network()
		e.managing(t, 1, "platform", swarmID, platformInIt, "10.0.0.0/8", map[string]any{"networks": []any{
			dockerNetwork("bridge", "bridge", "local", "172.17.0.0/16"), dockerNetwork("docker_gwbridge", "bridge", "local", "172.18.0.0/16"),
			dockerNetwork("ingress", "overlay", "swarm", "10.0.0.0/24"), dockerNetwork("qits-private", "overlay", "swarm", "10.231.0.0/20")}})
		e.using(t, 2, "laptop", nil, map[string]any{})
	}
	set := func(target, subnet string) {
		e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/"+target+"/swarm-subnet", map[string]any{"subnet": subnet}, nil)
	}
	ready := func() { both(); set("laptop", freeSubnet) }
	// requested is laptop with a switch that has not ended, and its id.
	requested := func() string {
		ready()
		var out struct{ Switch struct{ ID string } }
		e.Must(t, testkit.Admin, "POST", "/nodes/api/nodes/laptop/swarm", nil, &out)
		return out.Switch.ID
	}
	said := func(id, state string, problem any) map[string]any {
		return map[string]any{"newSwarm": map[string]any{"id": id, "state": state, "problem": problem}}
	}
	// asked is a state that an admin asks about, after do. subnet is for the node that is asked about.
	asked := func(node, subnet string, do func()) func() map[string]any {
		return func() map[string]any {
			do()
			return map[string]any{"authorization": admin, "node": node, "subnet": subnet}
		}
	}
	const byAdmin = ", asked by an admin"
	return map[string]func() map[string]any{
		"a node with a subnet for a swarm" + byAdmin: asked("laptop", freeSubnet, ready),
		"two swarms whose subnets conflict" + byAdmin: asked("laptop", freeSubnet, func() {
			both()
			e.managing(t, 2, "laptop", otherSwarm, laptopInIt, "10.0.0.0/8", nil)
		}),
		"a node whose subnet for a swarm conflicts" + byAdmin: asked("laptop", "172.17.0.0/20", func() { both(); set("laptop", "172.17.0.0/20") }),
		"a node that is being switched to a swarm" + byAdmin:  asked("laptop", freeSubnet, func() { requested() }),
		"a node whose switch to a swarm failed" + byAdmin: asked("laptop", freeSubnet, func() {
			id := requested()
			e.using(t, 2, "laptop", nil, said(id, "failed", "Docker cannot make the ingress network: operation not supported"))
		}),
		"a node that was switched to a swarm" + byAdmin: asked("laptop", freeSubnet, func() {
			id := requested()
			e.managing(t, 2, "laptop", otherSwarm, laptopInIt, freeSubnet, said(id, "done", nil))
		}),
		"a node without a subnet for a swarm" + byAdmin: asked("laptop", freeSubnet, both),
		"the machine of the platform, with a subnet for a swarm" + byAdmin: asked("laptop", freeSubnet, func() {
			ready()
			e.Must(t, "runner "+testkit.ID(2), "POST", "/nodes/api/nodes/"+testkit.ID(2)+"/agent-update", map[string]any{
				"platform": "linux-amd64", "installed": testkit.Build(testkit.AgentVersion), "platformHost": true, "failed": nil}, nil)
		}),
		"a node without Docker, with a subnet for a swarm" + byAdmin: asked("laptop", freeSubnet, func() {
			ready()
			e.using(t, 2, "laptop", map[string]any{"docker": nil}, map[string]any{"swarmState": nil, "networks": []any{}})
		}),
		"a node beside one whose agent does not report its subnets" + byAdmin: asked("laptop", freeSubnet, func() {
			ready()
			e.using(t, 1, "platform", nil, nil)
		}),
		"a node that is away, with a subnet for a swarm" + byAdmin: asked("laptop", freeSubnet, func() { e.twoMinutesAgo(ready) }),
		"a switch to a swarm, asked by the agent of the node": func() map[string]any {
			return map[string]any{"switch": requested(), "agentToken": agent}
		},
	}
}
