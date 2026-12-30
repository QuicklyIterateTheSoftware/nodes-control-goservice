package contracts_test

import (
	"maps"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	sharedSubnet = "10.231.0.0/20"
	laptopSubnet = "172.20.0.0/20"
	aService     = "10.231.7.33:443"
)

// shareStates are the provider states of the shared networks. platform manages a swarm with the network qits-private, laptop has Docker
// and is in no swarm, and spare has not joined. In the names, a node is laptop, and "its node" is platform, which shares.
func shareStates(t *testing.T, e *platform, network func()) map[string]func() map[string]any {
	private := dockerNetwork("qits-private", "overlay", "swarm", sharedSubnet)
	both := func(home string, networks ...any) {
		network()
		e.managing(t, 1, "platform", swarmID, platformInIt, "10.0.0.0/8", map[string]any{"networks": append([]any{
			dockerNetwork("bridge", "bridge", "local", "172.17.0.0/16"), dockerNetwork("ingress", "overlay", "swarm", "10.0.0.0/24")}, networks...)})
		e.using(t, 2, "laptop", nil, map[string]any{"localNetworks": []any{map[string]any{"interface": "eth0", "subnet": home}}})
	}
	says := func(node int, name string, more map[string]any) {
		body := testkit.ReportBody(27812, []string{"192.168.1.20"})
		maps.Copy(body, more)
		e.Must(t, "", "PUT", "/nodes/api/agent/report", body, nil, e.Agent(t, testkit.ID(node), name)...)
	}
	working := func(subnet, check string) map[string]any {
		return map[string]any{"shares": []any{map[string]any{"subnet": subnet, "state": "working", "services": 12, "check": check, "problem": nil}}}
	}
	share := func(target, network, subnet string) {
		e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/"+target+"/share", map[string]any{"network": network, "subnet": subnet, "dns": "dev-dns:5300"}, nil)
	}
	shared := func() {
		both("192.168.1.0/24", private)
		share("platform", "qits-private", sharedSubnet)
		says(1, "platform", working(sharedSubnet, aService))
	}
	set := func(state string) (trial string) {
		var out struct{ Uses []struct{ Trial string } }
		e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/shares/platform", map[string]any{"state": state}, &out)
		return out.Uses[0].Trial
	}
	said := func(trial, state string) {
		says(2, "laptop", map[string]any{"uses": []any{map[string]any{"subnet": sharedSubnet, "id": trial, "state": state, "problem": nil}}})
	}
	passed := func() string { shared(); id := set("trial"); said(id, "passed"); return id }
	on := func() { id := passed(); set("on"); said(id, "on") }
	asked := func(node, other string, do func()) func() map[string]any {
		return func() map[string]any {
			do()
			return map[string]any{"authorization": admin, "node": node, "other": other}
		}
	}
	const byAdmin, about = ", asked by an admin", ", asked by an admin about its node"
	return map[string]func() map[string]any{
		"a network that can be shared" + about:                       asked("platform", "laptop", func() { both("192.168.1.0/24", private) }),
		"a node without the network to share" + about:                asked("platform", "laptop", func() { both("192.168.1.0/24") }),
		"a network to share that another node uses" + about:          asked("platform", "laptop", func() { both("10.231.1.0/24", private) }),
		"a shared network that nobody uses" + about:                  asked("platform", "laptop", shared),
		"a shared network that nobody uses" + byAdmin:                asked("laptop", "platform", shared),
		"a shared network that a node uses" + about:                  asked("platform", "laptop", on),
		"a shared network that a node uses" + byAdmin:                asked("laptop", "platform", on),
		"a shared network whose trial has passed" + byAdmin: func() map[string]any {
			return map[string]any{"authorization": admin, "node": "laptop", "other": "platform", "trial": passed()}
		},
		"a shared network whose trial has expired" + byAdmin:         asked("laptop", "platform", func() { shared(); said(set("trial"), "expired") }),
		"a shared network, and a node that has not joined" + byAdmin: asked("spare", "platform", shared),
		"a shared network that overlaps with one of the node" + byAdmin: asked("laptop", "platform", func() {
			shared()
			e.using(t, 2, "laptop", nil, map[string]any{"localNetworks": []any{map[string]any{"interface": "eth0", "subnet": "10.231.1.0/24"}}})
		}),
		"a trial of a shared network, asked by the agent of the node": func() map[string]any {
			shared()
			return map[string]any{"agentToken": agent, "trial": set("trial")}
		},
		"a node that shares a network, asked by its agent": func() map[string]any {
			both("192.168.1.0/24", private)
			e.managing(t, 2, "laptop", otherSwarm, laptopInIt, "10.0.0.0/8", map[string]any{"networks": []any{dockerNetwork("apps", "overlay", "swarm", laptopSubnet)}})
			share("laptop", "apps", laptopSubnet)
			e.Clock.Add(time.Second)
			return map[string]any{"agentToken": agent}
		},
	}
}
