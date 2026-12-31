// Package contracts_test holds the service to what it promises (docs/openapi.yml, golden-masters/,
// the deployed consumers' pacts) and to what it needs of others (pacts/).
package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
	"golang.org/x/time/rate"

	agentcontracts "qits.wohlben.eu/nodes-control-goservice/internal/agent/contracts"
	"qits.wohlben.eu/nodes-control-goservice/internal/bus"
	"qits.wohlben.eu/nodes-control-goservice/internal/certificate"
	"qits.wohlben.eu/nodes-control-goservice/internal/idp"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
	"qits.wohlben.eu/nodes-control-goservice/internal/release"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/nodes-control-goservice/internal/terminals"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	artifactsgoldenmasters "qits.wohlben.eu/qits-artifacts-goservice-golden-masters"
	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/entitydocs"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/trust"
	releasegoldenmasters "qits.wohlben.eu/qits-release-golden-masters"
	systemgoldenmasters "qits.wohlben.eu/qits-system-golden-masters"
)

func TestMain(m *testing.M) {
	contracts.RoleFindingsFail = true
	testkit.Main(m)
}

// The callers of the golden masters. Their credentials are fixed texts, so that consumers can name them:
// "Bearer contract-qits-agent" is somebody with the role qits:agent.
const (
	bearer = "Bearer contract-"
	admin  = bearer + "qits-admin"
	robot  = bearer + "qits-agent"
	nobody = bearer + "no-role"
	// A service of the project qits, as its token says.
	service = bearer + "service-of-qits"
	// qits-orchestrator-goservice, allowed cross-project /srv/<project>/<component>/<name> container mounts.
	orchestrator = bearer + "orchestrator"
	// The runner of the target laptop.
	runner = bearer + "runner-of-laptop"
	// Tokens that the agent of the node laptop signs.
	agent           = "contract-agent-of-laptop"
	agentWrongClock = "contract-agent-of-laptop-ten-minutes-ago"
	agentUsedToken  = "contract-agent-of-laptop-used"
)

// platform is the service as it is deployed, behind its gate, and what a state can put in its place.
type platform struct {
	*testkit.Env
	t *testing.T
	// closed is a deployment without a public host. hasty waits for no answer about logs. In itself the agents update themselves.
	usual, busy, broken, closed, hasty, itself *url.URL
	// removes is a deployment whose agents remove what is unused, and remover its nodes.
	removes   *url.URL
	remover   *nodes.Nodes
	now       atomic.Pointer[url.URL]
	usedToken atomic.Value
	// leave ends what a state has left running.
	leave func()
}

// start runs the service behind a proxy that turns the callers' fixed texts into real credentials. An
// agent's token works once, so each call gets a new one.
func start(t *testing.T) (*platform, string) {
	t.Helper()
	p := &platform{Env: testkit.Start(t), t: t, leave: func() {}}
	at := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	p.usual = at(p.URL)
	none := rate.NewLimiter(0, 0)
	p.busy = at(p.Serve(t, p.Nodes, &server.Limits{Joins: none, Refused: none, PerNode: func() *rate.Limiter { return none }, PerDocker: func() *rate.Limiter { return none }, Downloads: none}))
	gone := testkit.OpenDB(t)
	gone.Close()
	p.broken = at(p.Serve(t, nodes.New(&nodes.Nodes{
		Pool: gone, Targets: p.System, Network: nodes.Default, Domain: testkit.Domain, Now: p.Clock.Now, Random: p.Random, Log: slog.New(slog.DiscardHandler),
	}), nil))
	p.hasty = at(p.Serve(t, nodes.New(&nodes.Nodes{
		Pool: p.Pool, Targets: p.System, Network: nodes.Default, Domain: testkit.Domain, Now: p.Clock.Now, Random: p.Random, Log: slog.New(slog.DiscardHandler),
		LogWait:   10 * time.Millisecond,
		Terminals: terminals.NewManager(terminals.Options{StartTimeout: 25 * time.Millisecond, GlancesStartTimeout: 25 * time.Millisecond, Now: p.Clock.Now, Log: slog.New(slog.DiscardHandler)}),
	}), nil))
	p.itself = at(p.Serve(t, nodes.New(&nodes.Nodes{
		Pool: p.Pool, Targets: p.System, Network: nodes.Default, Domain: testkit.Domain, Now: p.Clock.Now, Random: p.Random, Log: slog.New(slog.DiscardHandler),
		OwnUpdates: true,
	}), nil))
	p.remover = nodes.New(&nodes.Nodes{
		Pool: p.Pool, Targets: p.System, Network: nodes.Default, Domain: testkit.Domain, Now: p.Clock.Now, Random: p.Random, Log: slog.New(slog.DiscardHandler),
		RemoveUnused: true,
	})
	p.removes = at(p.Serve(t, p.remover, nil))
	p.Outside.None = true
	p.closed = at(p.Serve(t, p.Nodes, nil))
	p.now.Store(p.usual)

	srv := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(p.now.Load())
		if role, ok := strings.CutPrefix(r.In.Header.Get("Authorization"), bearer); ok {
			caller := strings.Replace(role, "qits-", "qits:", 1)
			switch caller {
			case "qits:admin":
				caller = testkit.Admin
			case "qits:idp":
				caller = testkit.QitsIdp
			case "service-of-qits":
				caller = serviceOfQits
			case "orchestrator":
				caller = testkit.Orchestrator + " of qits"
			case "app-of-the-phone":
				caller = "phone " + deviceID + " of " + personID
			case "person":
				caller = "person " + personID
			case "runner-of-laptop":
				caller = "runner " + testkit.ID(2)
			case "no-role":
				caller = "qits:contracts-stranger"
			}
			r.Out.Header.Set("Authorization", "Bearer "+p.Bearer(t, caller))
		}
		claims := p.Claims(testkit.ID(2))
		switch r.In.Header.Get("Nodes-Agent-Token") {
		case agent:
			r.Out.Header.Set("Nodes-Agent-Token", testkit.Sign(t, "laptop", claims))
		case agentWrongClock:
			then := p.Clock.Now().Add(-10 * time.Minute)
			claims["iat"], claims["exp"] = then.Unix(), then.Add(time.Minute).Unix()
			r.Out.Header.Set("Nodes-Agent-Token", testkit.Sign(t, "laptop", claims))
		case agentUsedToken:
			r.Out.Header.Set("Nodes-Agent-Token", p.usedToken.Load().(string))
		}
	}})
	t.Cleanup(srv.Close)
	return p, srv.URL
}

// noSuggestion is the id of none.
const noSuggestion = "00000000-0000-4000-8000-0000000000ff"

// states are the provider states of the golden masters: what each sets up, and its params.
func states(t *testing.T, e *platform) map[string]func() map[string]any {
	params := func(caller string, more ...string) map[string]any {
		out := map[string]any{"authorization": caller}
		for i := 0; i < len(more); i += 2 {
			out[more[i]] = more[i+1]
		}
		return out
	}
	// platform is a gateway, laptop is a node with an open port that calls it at home, and spare has not
	// joined.
	network := func() {
		e.Sync(t, "platform", "laptop", "spare")
		e.Gateway(t, "platform")
		e.Join(t, "platform", "platform")
		e.Join(t, "laptop", "laptop")
		e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/allowed-ports", `{"ports":[{"protocol":"tcp","port":22}]}`, nil)
		e.Report(t, testkit.ID(1), "platform", 27812, []string{"192.168.1.5"})
		e.Report(t, testkit.ID(2), "laptop", 27812, []string{"192.168.1.20"}, map[string]any{
			"peer": testkit.ID(1), "way": "gateway", "gateway": testkit.ID(1), "since": e.Clock.Now(), "problem": "no answer from 192.168.1.5:27812",
		})
		e.Must(t, testkit.Admin, "PUT", "/nodes/api/direct-connections/laptop/platform", `{"address":"192.168.1.5"}`, nil)
	}
	// home is platform as a gateway that sees laptop and nas at one outside address.
	home := func() {
		e.Sync(t, "platform", "laptop", "nas")
		e.Gateway(t, "platform")
		for _, name := range []string{"platform", "laptop", "nas"} {
			e.Join(t, name, name)
		}
		var paths []map[string]any
		for _, n := range []int{2, 3} {
			paths = append(paths, map[string]any{"peer": testkit.ID(n), "way": "gateway", "gateway": testkit.ID(1), "since": e.Clock.Now(), "seenAt": "198.51.100.1"})
		}
		e.Report(t, testkit.ID(1), "platform", 27812, nil, paths...)
		e.Report(t, testkit.ID(2), "laptop", 27812, []string{"192.168.1.20"})
		e.Report(t, testkit.ID(3), "nas", 27812, []string{"192.168.1.5"})
	}
	suggested := func() string {
		home()
		body := testkit.ReportBody(27812, []string{"192.168.1.20"})
		body["tests"] = []any{map[string]any{"peer": testkit.ID(3), "address": "192.168.1.5", "port": 27812, "roundTripMicros": 850, "testedAt": e.Clock.Now()}}
		e.Must(t, "", "PUT", "/nodes/api/agent/report", body, nil, e.Agent(t, testkit.ID(2), "laptop")...)
		var made []struct{ ID string }
		e.Must(t, testkit.Admin, "GET", "/nodes/api/suggestions", nil, &made)
		return made[0].ID
	}
	// all names what every operation with roles needs. Whoever is refused by role is refused before it is read.
	all := []string{"node", "laptop", "other", "platform", "suggestion", noSuggestion, "service", "dev-qits-release", "terminal", noTerminal}
	// asks is what the runner of laptop says of its machine.
	asks := func(installed string) map[string]any {
		return params(runner, "node", testkit.ID(2), "platform", "linux-amd64", "installed", testkit.Build(installed))
	}
	const newer = "2026.1225.1"
	ask := func(node int, installed string, failed any) (out struct{ OfferedAt *time.Time }) {
		e.Must(t, "runner "+testkit.ID(node), "POST", "/nodes/api/nodes/"+testkit.ID(node)+"/agent-update", map[string]any{
			"platform": "linux-amd64", "installed": testkit.Build(installed), "platformHost": false, "failed": failed}, &out)
		return out
	}
	stopped := func() {
		network()
		ask(1, testkit.AgentVersion, nil)
		// The runners update the agents here, and the updater of laptop asks all the same.
		e.Must(t, "", "POST", "/nodes/api/agent/update", map[string]any{"platform": "linux-amd64", "installed": testkit.Build(testkit.AgentVersion), "proven": true, "failed": nil},
			nil, e.Agent(t, testkit.ID(2), "laptop")...)
		e.Store.Release(newer)
		offer := ask(2, testkit.AgentVersion, nil)
		ask(2, testkit.AgentVersion, map[string]any{"offeredAt": offer.OfferedAt, "reason": "it did not stay up and was put back"})
	}
	// itself is what the updater of laptop says of its machine. platform is there too, and has the agent of before.
	itself := func(installed, offered string) map[string]any {
		network()
		e.now.Store(e.itself)
		for node, name := range map[int]string{1: "platform", 2: "laptop"} {
			askItself(t, e, node, name)
		}
		e.Store.Release(offered)
		return map[string]any{"agentToken": agent, "installed": testkit.Build(installed)}
	}
	out := map[string]func() map[string]any{
		// platform is a gateway in all of them, so laptop comes first, except where that has to install it too.
		"a new release of the agent, asked by the updater of a node": func() map[string]any { return itself(testkit.AgentVersion, newer) },
		"a new release of the agent that another node installs first, asked by the updater of a node": func() map[string]any {
			out := itself(testkit.AgentVersion, newer)
			e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/platform/public-addresses", `{"addresses":[]}`, nil)
			return out
		},
		"the newest agent, asked by the updater of a node": func() map[string]any { return itself(testkit.AgentVersion, testkit.AgentVersion) },
		"a new release of the agent, asked by the runner of a node": func() map[string]any {
			network()
			ask(1, testkit.AgentVersion, nil)
			e.Store.Release(newer)
			return asks(testkit.AgentVersion)
		},
		"a new release of the agent that another node installs first, asked by the runner of a node": func() map[string]any {
			e.Sync(t, "platform", "laptop")
			for i, name := range []string{"platform", "laptop"} {
				e.Join(t, name, name)
				e.Report(t, testkit.ID(i+1), name, 27812, nil)
			}
			e.Store.Release(newer)
			ask(1, testkit.AgentVersion, nil)
			return asks(testkit.AgentVersion)
		},
		"the newest agent, asked by the runner of a node": func() map[string]any {
			network()
			return asks(testkit.AgentVersion)
		},
		"nodes, asked by the runner of one with wrong values": func() map[string]any { network(); return asks(testkit.AgentVersion) },
		"a node that was removed, asked by its runner": func() map[string]any {
			network()
			e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
			return asks(testkit.AgentVersion)
		},
		"no release of the agent, asked by the runner of a node": func() map[string]any {
			network()
			e.Store.Release("")
			return asks(testkit.AgentVersion)
		},
		"an update of the agents that has stopped, asked by an admin":                            func() map[string]any { stopped(); return params(admin) },
		"an update of the agents that has stopped, asked by an admin to go on without that node": func() map[string]any { stopped(); return params(admin) },

		// Refused before the operation: by the gate without a credential, by the roles with one.
		"nodes, asked without a sign-in": func() map[string]any {
			network()
			out := params("", all...)
			delete(out, "authorization")
			return out
		},
		"nodes, asked by somebody without a role": func() map[string]any { network(); return params(nobody, all...) },
		"nodes, asked by an agent of the platform": func() map[string]any {
			network()
			return params(robot, "node", "laptop", "other", "platform", "address", "192.168.7.7", "service", "dev-qits-release")
		},

		// laptop sent its values 5 s ago, platform 2 minutes ago, and spare has not joined.
		"the resources of nodes, asked by an agent of the platform": func() map[string]any {
			network()
			measured := func(node int, name string, busy, load any, unmeasurable ...string) {
				e.Must(t, "", "PUT", "/nodes/api/agent/resources", map[string]any{
					"memory": map[string]any{"totalBytes": 8331116544, "availableBytes": 5368709120, "usedBytes": 2962407424},
					"cpu":    map[string]any{"cores": 4, "busyPercent": busy},
					"load":   load,
					"fileSystems": []any{
						map[string]any{"mountPoint": "/", "sizeBytes": 250375106560, "usedBytes": 98784247808, "availableBytes": 138826170368},
						map[string]any{"mountPoint": "/boot/efi", "sizeBytes": 535805952, "usedBytes": 6418432, "availableBytes": 529387520},
					},
					"unmeasurableMountPoints": append([]string{}, unmeasurable...),
				}, nil, e.Agent(t, testkit.ID(node), name)...)
			}
			now := e.Clock.Now()
			e.Clock.Set(now.Add(-2 * time.Minute))
			measured(1, "platform", nil, nil) // an agent from before nodes-71
			e.Clock.Set(now.Add(-5 * time.Second))
			measured(2, "laptop", 12.5, map[string]any{ // a container whose work waits for its disk
				"seconds": 30,
				"average": map[string]any{"oneMinute": 23.7, "cpus": 12, "of": "host"},
				"busy":    map[string]any{"percent": 17.3, "cpus": 4, "of": "host"},
				"waiting": map[string]any{"cpuPercent": 1.2, "ioPercent": 93.4, "allIoPercent": 71.5, "of": "container"},
			}, "/home")
			e.Clock.Set(now)
			return params(robot)
		},
		"no nodes, asked by an admin": func() map[string]any { return params(admin) },
		"nodes, asked by an admin with wrong values": func() map[string]any {
			network()
			return params(admin, "node", "laptop", "other", "platform", "service", "dev-qits-release")
		},
		"as many gateways as there can be, asked by an admin": func() map[string]any {
			network()
			e.Exec(t, `INSERT INTO node (id, target_name, name, revision)
				SELECT ('0198c0de-0000-7000-8000-' || lpad(n::text, 12, '0'))::uuid, 'gateway-' || n, 'gateway-' || n, 1 FROM generate_series(100, 144) n`)
			e.Exec(t, `INSERT INTO public_address (node_id, address, port)
				SELECT id, '203.0.113.99', 27812 FROM node WHERE target_name LIKE 'gateway-%'`)
			return params(admin, "node", "laptop")
		},
		"a target that is not known here while qits-system is away, asked by an admin": func() map[string]any {
			network()
			e.System.Fail(errors.New("away"))
			return params(admin, "node", "nowhere")
		},
		"nodes without a direct connection, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "laptop", "other", "spare")
		},
		"a direct connection to an address that nobody reported, asked by an agent of the platform": func() map[string]any {
			network()
			e.Must(t, testkit.Admin, "PUT", "/nodes/api/direct-connections/laptop/platform", `{"address":"192.168.7.7"}`, nil)
			return params(robot, "node", "laptop", "other", "platform", "address", "192.168.1.5")
		},
		"a suggestion that was accepted, asked by an admin": func() map[string]any {
			id := suggested()
			e.Must(t, testkit.Admin, "POST", "/nodes/api/suggestions/"+id+"/accept", nil, nil)
			return params(admin, "suggestion", id)
		},
		"the stream of use, asked by a page of another origin": func() map[string]any { return params(admin) },
		// Counted as the handler does it, without connections: those would be closed after 10 s in which they ask for nothing.
		"as many streams of use as one caller can have, asked by an admin": func() map[string]any {
			var left []func()
			for range nodes.MaxUseStreamsPerCaller {
				leave, err := e.Nodes.OpenUse(testkit.Admin)
				if err != nil {
					t.Fatal(err)
				}
				left = append(left, leave)
			}
			e.leave = func() {
				for _, leave := range left {
					leave()
				}
			}
			return params(admin)
		},
		"no such suggestion, asked by an admin": func() map[string]any { return params(admin, "suggestion", noSuggestion) },

		// The agent.
		"nodes, asked by the agent of one that has the list already": func() map[string]any {
			network()
			_, header, _ := e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, e.Agent(t, testkit.ID(2), "laptop")...)
			return map[string]any{"agentToken": agent, "etag": header.Get("ETag")}
		},
		// The only peer has a test, so that a consumer can bind its fields: a pact has one form for all elements.
		"a node at the place of its gateway, asked by the agent of the node": func() map[string]any {
			e.Sync(t, "platform", "laptop")
			e.Gateway(t, "platform")
			e.Join(t, "platform", "platform")
			e.Join(t, "laptop", "laptop")
			e.Report(t, testkit.ID(1), "platform", 27812, []string{"192.168.1.5"}, map[string]any{
				"peer": testkit.ID(2), "way": "gateway", "gateway": testkit.ID(1), "since": e.Clock.Now(), "seenAt": "203.0.113.7",
			})
			e.Report(t, testkit.ID(2), "laptop", 27812, []string{"192.168.1.20"})
			return map[string]any{"agentToken": agent}
		},
		"nodes, asked by the agent of one with wrong values": func() map[string]any {
			network()
			return map[string]any{"agentToken": agent}
		},
		"nodes, asked by the agent of one whose clock is ten minutes slow": func() map[string]any {
			network()
			return map[string]any{"agentToken": agentWrongClock}
		},
		"nodes, asked by the agent of one with a token that was used": func() map[string]any {
			network()
			token := e.Agent(t, testkit.ID(2), "laptop")
			e.Must(t, "", "GET", "/nodes/api/agent/peers", nil, nil, token...)
			e.usedToken.Store(token[1])
			return map[string]any{"agentToken": agentUsedToken}
		},
		"nodes, asked too often by the agent of one": func() map[string]any {
			network()
			e.now.Store(e.busy)
			return map[string]any{"agentToken": agent}
		},

		// Joining.
		"a release of the agent": func() map[string]any {
			e.Sync(t, "laptop")
			e.Token(t, "laptop")
			var sha string
			if err := e.Pool.QueryRow(t.Context(), "SELECT sha256 FROM join_script LIMIT 1").Scan(&sha); err != nil {
				t.Fatal(err)
			}
			return map[string]any{"platform": "linux-amd64", "version": testkit.AgentVersion, "sha256": sha}
		},
		"a release of the agent, downloaded too often": func() map[string]any {
			e.now.Store(e.busy)
			return map[string]any{"platform": "linux-amd64", "version": testkit.AgentVersion}
		},
		"no release of the agent": func() map[string]any {
			e.Sync(t, "laptop")
			e.Store.Release("")
			return map[string]any{"platform": "linux-amd64", "authorization": admin}
		},
		"no such join script or agent version": func() map[string]any {
			return map[string]any{"platform": "linux-amd64", "version": "2026.0101.000000", "sha256": strings.Repeat("0", 64)}
		},
		"a join token of the first node": func() map[string]any {
			e.Sync(t, "platform")
			return testkit.JoinBody(e.Token(t, "platform"), "platform")
		},
		"a join token, and keys that another node has": func() map[string]any {
			network()
			return testkit.JoinBody(e.Token(t, "spare"), "laptop")
		},
		"a join token, and a key that is none": func() map[string]any {
			network()
			out := testkit.JoinBody(e.Token(t, "spare"), "spare")
			out["publicKey"] = "no key"
			return out
		},
		"a join token, and no free address": func() map[string]any {
			network()
			e.Exec(t, `INSERT INTO node (id, target_name, name, address, public_key, signing_key, joined_at, revision)
				SELECT gen_random_uuid(), 'node-' || n, 'node-' || n, ('100.97.0.' || n)::inet, 'k' || n, 's' || n, $1, 1
				FROM generate_series(3, 254) n`, e.Clock.Now())
			return testkit.JoinBody(e.Token(t, "spare"), "spare")
		},
		"too many joins": func() map[string]any {
			network()
			out := testkit.JoinBody(e.Token(t, "spare"), "spare")
			e.Token(t, "spare") // replaces it: only joins with a token that does not work are counted
			e.now.Store(e.busy)
			return out
		},
		"a join while the service has no database": func() map[string]any {
			network()
			out := testkit.JoinBody(e.Token(t, "spare"), "spare")
			out["platform"] = "linux-amd64"
			out["version"] = "2026.0101.000000"
			out["sha256"] = strings.Repeat("a", 64)
			e.now.Store(e.broken)
			return out
		},

		// The names.
		"names of nodes, asked without a project":           func() map[string]any { network(); return map[string]any{} },
		"names of nodes, asked for another project":         func() map[string]any { network(); return map[string]any{} },
		"names of nodes, while the service has no database": func() map[string]any { e.now.Store(e.broken); return map[string]any{} },

		"two nodes at one place, asked by the agent of one": func() map[string]any {
			home()
			return map[string]any{"agentToken": agent}
		},
		"a suggested direct connection, asked by an admin": func() map[string]any { return params(admin, "suggestion", suggested()) },
		"nodes, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "laptop", "other", "platform", "address", "192.168.1.5")
		},
		"nodes without the one that is to be created, asked by an admin": func() map[string]any {
			network()
			e.System.Fail(errors.New("away")) // it is not needed
			return params(admin, "node", "buildbox")
		},
		"a node to create or rename whose name another has, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "laptop", "other", "platform")
		},
		"a node that has allotments, asked by an admin who deletes it": func() map[string]any {
			network()
			e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/allotments/dev-qits-release", `{"percent":40}`, nil)
			return params(admin, "node", "laptop")
		},
		"a node whose proxy has no port, asked by an admin": func() map[string]any {
			network()
			e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/proxy", `{"state":"on"}`, nil)
			body := testkit.ReportBody(27812, []string{"192.168.1.20"})
			body["proxy"] = map[string]any{"problem": "listen tcp4 127.0.0.1:47813: bind: address already in use"}
			e.Must(t, "", "PUT", "/nodes/api/agent/report", body, nil, e.Agent(t, testkit.ID(2), "laptop")...)
			return params(admin, "node", "laptop")
		},
		"a target that has not joined, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "spare")
		},
		"a target that has not joined, asked by an admin for a machine outside": func() map[string]any {
			network()
			return params(admin, "node", "spare")
		},
		"a service without a public address, asked by an admin for a machine outside": func() map[string]any {
			network()
			e.now.Store(e.closed)
			return params(admin, "node", "spare")
		},
		"no such target, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "nowhere", "other", "platform", "service", "dev-qits-release")
		},
		"nodes, asked by the agent of one": func() map[string]any {
			network()
			return map[string]any{"agentToken": agent}
		},
		"a node that was removed, asked by its agent": func() map[string]any {
			network()
			e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
			return map[string]any{"agentToken": agent}
		},
		"a join token": func() map[string]any {
			network()
			return testkit.JoinBody(e.Token(t, "spare"), "spare")
		},
		"a join token that was used": func() map[string]any {
			network()
			token := e.Token(t, "spare")
			e.Must(t, "", "POST", "/join", testkit.JoinBody(token, "spare"), nil)
			return testkit.JoinBody(token, "another")
		},
		"names of nodes": func() map[string]any { network(); return map[string]any{} },
	}
	laptop := func() *docker { network(); return withDocker(t, e) }
	maps.Copy(out, containerStates(t, e, laptop))
	maps.Copy(out, serviceStates(t, e, laptop))
	maps.Copy(out, subnetStates(t, e, network))
	maps.Copy(out, shareStates(t, e, network))
	maps.Copy(out, deviceStates(t, e, network))
	maps.Copy(out, cleanupStates(t, laptop))
	maps.Copy(out, publicEndpointStates(t, e, network))
	maps.Copy(out, mirrorStates(t, laptop))
	maps.Copy(out, backupStates(t, e, laptop))
	maps.Copy(out, managedAndTerminalStates(t, e, laptop))
	return out
}

// askItself is a question of the updater of a node with the agent of before.
func askItself(t *testing.T, e *platform, node int, name string) {
	t.Helper()
	usual := e.URL
	e.URL = e.itself.String()
	defer func() { e.URL = usual }()
	e.Must(t, "", "POST", "/nodes/api/agent/update", map[string]any{"platform": "linux-amd64", "installed": testkit.Build(testkit.AgentVersion), "proven": true, "failed": nil},
		nil, e.Agent(t, testkit.ID(node), name)...)
}

func setUp(env *platform) func(*testing.T, string) map[string]any {
	return func(t *testing.T, state string) map[string]any {
		t.Helper()
		enter, ok := states(t, env)[state]
		if !ok {
			t.Fatalf("no provider state %q", state)
		}
		env.leave()
		env.Reset(t)
		env.now.Store(env.usual)
		params := enter()
		env.Quiet(t)
		return params
	}
}

func TestOpenAPI(t *testing.T) {
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{Register: func(mux contracts.Mux) {
		server.Register(mux, server.Deps{Auth: &auth.Validator{}, Probes: &health.Registry{}})
	}})
}

// TestGoldenMasters replays the recordings of the service.
func TestGoldenMasters(t *testing.T) {
	env, url := start(t)
	contracts.CheckGoldenMasters(t, golden(env, url))
}

// golden is how the recordings are replayed, what each operation publishes included.
func golden(env *platform, url string) contracts.GoldenOptions {
	return contracts.GoldenOptions{
		BaseURL: url,
		Setup:   setUp(env),
		PublishedEvents: func() (events []contracts.PublishedEvent) {
			for _, event := range env.Events.Take() {
				events = append(events, contracts.PublishedEvent{Name: event.Name, Payload: event.Payload})
			}
			return events
		},
		Scenarios: []contracts.EventScenario{
			{Name: "node-lost", Run: func(ctx context.Context) error { return env.lose(ctx, false) }},
			{Name: "node-back", Run: func(ctx context.Context) error { return env.lose(ctx, true) }},
			{Name: "maintenance-over", Run: func(ctx context.Context) error {
				if err := env.lose(ctx, false); err != nil { // the maintenance of this one ends by itself
					return err
				}
				env.Events.Take()
				env.Clock.Add(4 * time.Hour)
				return env.Nodes.TendMaintenance(ctx)
			}},
			{Name: "container-oom-killed", Run: func(ctx context.Context) error {
				setUp(env)(env.t, "no nodes, asked by an admin")
				states(env.t, env)["a container that ended by itself, asked by an admin"]()
				for _, event := range env.Events.Take(nodes.NodeOomKilled) { // without what the way there has told
					if _, err := env.Events.Publish(ctx, event); err != nil {
						return err
					}
				}
				return nil
			}},
		},
	}
}

// lose has the laptop, which is in maintenance, not call for a while, and be back.
func (p *platform) lose(ctx context.Context, back bool) error {
	p.leave()
	p.Reset(p.t)
	p.now.Store(p.usual)
	p.Sync(p.t, "alpha", "laptop")
	p.Join(p.t, "alpha", "alpha")
	p.Join(p.t, "laptop", "laptop")
	p.Report(p.t, testkit.ID(2), "laptop", 27812, nil)
	p.Must(p.t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/maintenance", map[string]any{"until": "4h", "reason": "kernel upgrade"}, nil)
	if err := p.Nodes.TellHappenings(ctx); err != nil {
		return err
	}
	watch := func() error {
		p.Clock.Add(time.Minute)
		p.Report(p.t, testkit.ID(1), "alpha", 27812, nil)
		return p.Nodes.WatchContacts(ctx)
	}
	p.Events.Take()
	for range 11 {
		if err := watch(); err != nil {
			return err
		}
	}
	if !back {
		return nil
	}
	p.Events.Take()
	p.Report(p.t, testkit.ID(2), "laptop", 27812, nil)
	return watch()
}

// ofPeople is why a token without any role is not enough for the devices.
const ofPeople = "a person is known by the kind of their credential, not by a role, and this caller is none"

func TestRoles(t *testing.T) {
	env, url := start(t)
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{BaseURL: url, Setup: setUp(env)},
		Authorization: func(t *testing.T, roles ...string) string {
			return "Bearer " + env.Idp.Mint(t, "caller", roles...)
		},
		Exceptions: map[string]string{
			"listDevices any token":         ofPeople,
			"createDevice any token":        ofPeople,
			"getDevice any token":           ofPeople,
			"removeDevice any token":        ofPeople,
			"getDeviceConnection any token": ofPeople,
		},
	})
}

// TestConsumerPacts verifies the pacts of every deployed consumer.
func TestConsumerPacts(t *testing.T) {
	request, recordings := verification(t)
	contracts.Verify(t, contracts.Options{Request: request, Golden: recordings})
}

// TestPactsOfThisRepository verifies the committed pact of the agent, which is a consumer in this
// repository. It is a test of its own: a release leaves TestConsumerPacts out while nothing is deployed.
func TestPactsOfThisRepository(t *testing.T) {
	request, recordings := verification(t)
	contracts.Verify(t, contracts.Options{
		Provider: "nodes-control-goservice", Required: true, PactDirs: []string{"../../" + contracts.PactsDir}, Request: request, Golden: recordings,
		DeployedPactsDir: t.TempDir(), ReportDir: t.TempDir(), // the deployed ones have their own test and report
	})
}

// verification is the service with its states, for the verifier, and its recordings, from which the verifier
// has the service publish the events that a consumer reads.
func verification(t *testing.T) (provider.VerifyRequest, contracts.GoldenOptions) {
	t.Helper()
	env, url := start(t)
	enter := setUp(env)
	handlers := models.StateHandlers{}
	for state := range states(t, env) {
		handlers[state] = func(entering bool, _ models.ProviderState) (models.ProviderStateResponse, error) {
			if !entering {
				return nil, nil
			}
			return enter(t, state), nil
		}
	}
	return provider.VerifyRequest{ProviderBaseURL: url, StateHandlers: handlers}, golden(env, url)
}

func ownPacts(t *testing.T) []contracts.ConsumerPact {
	t.Helper()
	row := func(state, operation string, call func(context.Context, *system.Client, contracts.Operation) error, consumes ...string) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger: contracts.OnOperation("createJoinToken"), State: state, OperationID: operation, Consumes: consumes,
			Client: "internal/system.Client.get",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return call(ctx, &system.Client{Base: base + "/system", HTTP: http.DefaultClient}, op)
			},
		}
	}
	// The two calls for a program are one after the other in the client; each is recorded by itself.
	program := func(operation string, call func(context.Context, *programs.Programs, contracts.Operation) error, consumes ...string) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger: contracts.OnSchedule("every 5 minutes"), State: "a daemon with two versions", OperationID: operation, Consumes: consumes,
			Client: "internal/programs.Programs.get",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return call(ctx, &programs.Programs{Base: base + "/artifacts", HTTP: http.DefaultClient}, op)
			},
		}
	}
	client := func(state, operation, variant string, body []byte, call func(context.Context, *idp.Client, contracts.Operation) error, consumes ...string) contracts.GoldenRow {
		kind := ""
		if body != nil {
			kind = "application/json"
		}
		return contracts.GoldenRow{
			Trigger: contracts.OnSchedule("every 10 seconds"), State: state, OperationID: operation, Variant: variant, Consumes: consumes, Client: "internal/idp.Client.call",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"}, Body: body, BodyType: kind,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r := http.Request{Header: http.Header{"Authorization": {op.Params["authorization"]}}}
				id, secret, _ := r.BasicAuth()
				return call(ctx, &idp.Client{Base: base + "/idp", ID: id, Secret: secret, HTTP: http.DefaultClient}, op)
			},
		}
	}
	ends := func(ctx context.Context, c *idp.Client, op contracts.Operation) error {
		return c.Decommission(ctx, op.Params["clientId"])
	}
	token := func(state, operation, variant string, body []byte, call func(context.Context, *idp.Client, contracts.Operation) error, consumes ...string) contracts.GoldenRow {
		kind := ""
		if body != nil {
			kind = "application/json"
		}
		return contracts.GoldenRow{
			Trigger: contracts.OnOperation("openTerminal"), State: state, OperationID: operation, Variant: variant, Consumes: consumes, Client: "internal/idp.Client.call",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"}, Body: body, BodyType: kind,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r := http.Request{Header: http.Header{"Authorization": {op.Params["authorization"]}}}
				id, secret, _ := r.BasicAuth()
				return call(ctx, &idp.Client{Base: base + "/idp", ID: id, Secret: secret, HTTP: http.DefaultClient}, op)
			},
		}
	}
	revokeToken := func(ctx context.Context, c *idp.Client, op contracts.Operation) error {
		return c.RevokeToken(ctx, op.Params["tokenId"])
	}
	list := row("a declared target", "listTargets", func(ctx context.Context, c *system.Client, _ contracts.Operation) error {
		got, err := c.Targets(ctx)
		if err == nil && (len(got) == 0 || got[0].ID == "" || got[0].Name == "") {
			err = fmt.Errorf("targets %+v", got)
		}
		return err
	}, "$[*].id", "$[*].name")

	// Merge puts what is read of qits-system, answers and events, into one file.
	return contracts.Merge(t,
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{
			Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint, Grant: auth.PactGrant,
			IntrospectToken: auth.PactIntrospectToken, IntrospectSession: auth.PactIntrospectSession,
		}),
		contracts.MustReadGoldenMasters(t, idpgoldenmasters.FS, "qits-idp-service").Pact(t, "nodes-control-goservice", nil,
			client("a service client with the system role", "commissionClient", "(node-mirror)", []byte(`{"contextId":"dev","contextKind":"node-mirror"}`),
				func(ctx context.Context, c *idp.Client, _ contracts.Operation) error {
					_, _, err := c.Commission(ctx, "dev")
					return err
				}, "clientId", "secret"),
			client("a commissioned client", "decommissionClient", "", nil, ends),
			client("no commissioned client with the given id", "decommissionClient", "(gone already)", nil, ends),
			token("a release step's token being commissioned to expire", "commissionToken", "(glances image-pull)",
				[]byte(`{"contextKind":"image-pull","contextId":"glances laptop","gitRefs":[],"expiresIn":300}`),
				func(ctx context.Context, c *idp.Client, _ contracts.Operation) error {
					_, _, err := c.CommissionImagePull(ctx, "glances laptop")
					return err
				}, "tokenId", "token"),
			token("a commissioned token", "deleteToken", "(glances image-pull)", nil, revokeToken),
			token("no commissioned token with the given id", "deleteToken", "(glances image-pull, gone already)", nil, revokeToken),
		),
		contracts.CertificatesPact(t, certificatesgoldenmasters.FS, contracts.CertificatesCalls{Fetch: tlscert.PactFetch, IssueWorkload: trust.PactIssueWorkload}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish: eventstream.PactPublish, Body: eventstream.PactEventBody, Newest: eventstream.PactNewest,
			After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
			Listeners: []contracts.CatchUpListener{
				{ConsumerID: bus.RenamedConsumerID, Names: []string{bus.TargetRenamed}},
				{ConsumerID: bus.UserConsumerID, Names: []string{bus.UserDeleted}, ReplayFromEpoch: true},
				{ConsumerID: certificate.ListenerID, Names: certificate.Events},
			},
		}),
		contracts.MustReadGoldenMasters(t, artifactsgoldenmasters.FS, "qits-artifacts-goservice").Pact(t, "nodes-control-goservice", nil,
			program("listDaemonVersions", func(ctx context.Context, p *programs.Programs, op contracts.Operation) error {
				list, err := p.List(ctx, op.Params["daemon"])
				if err == nil && list[0].Version != op.Params["version"] {
					err = fmt.Errorf("the newest version is %q", list[0].Version)
				}
				return err
			}, "$.versions[*].version", "$.versions[*].digest"),
			program("getDaemon", func(ctx context.Context, p *programs.Programs, op contracts.Operation) error {
				_, err := p.Read(ctx, op.Params["daemon"], op.Params["version"])
				return err
			}),
		),
		contracts.MustReadGoldenMasters(t, releasegoldenmasters.FS, "qits-release-service").Pact(t, "nodes-control-goservice", nil,
			contracts.GoldenRow{
				Trigger:     contracts.OnOperation("createPublicEndpoint"),
				State:       "a rotated daemon signing key",
				OperationID: "getDaemonSigningKeys",
				Client:      "internal/release.Client.DaemonSigningKeys",
				Consumes:    []string{"$.keys[*].publicKey"},
				Call: func(ctx context.Context, base string, _ contracts.Operation) error {
					c := &release.Client{Base: base + "/release", HTTP: http.DefaultClient}
					keys, err := c.DaemonSigningKeys(ctx)
					if err == nil && len(keys) == 0 {
						err = errors.New("no daemon signing keys")
					}
					return err
				},
			},
		),
		contracts.MustReadGoldenMasters(t, systemgoldenmasters.FS, "qits-system-goservice").Pact(t, "nodes-control-goservice", nil,
			list,
		),
		contracts.MustReadGoldenMasters(t, systemgoldenmasters.FS, "qits-system-goservice").EventPact(t, "nodes-control-goservice",
			// The listener reads nothing of it, and a pact has to name something: the target is what it is about.
			contracts.GoldenEvent{
				Event: bus.TargetRenamed, State: "a declared target to rename", OperationID: "patchTarget", Listener: bus.RenamedConsumerID,
				Consumes: []string{"targetId"}, Handle: targetRenamed,
			},
		),
		contracts.MustReadGoldenMasters(t, idpgoldenmasters.FS, "qits-idp-service").EventPact(t, "nodes-control-goservice", contracts.GoldenEvent{
			Event: bus.UserDeleted, State: "an admin signed in to the CLI", OperationID: "deleteUser", Listener: bus.UserConsumerID,
			Consumes: []string{"userId"}, Handle: userDeleted,
		}),
		contracts.MustReadGoldenMasters(t, certificatesgoldenmasters.FS, "qits-certificates-service").Pact(t, "nodes-control-goservice", nil,
			contracts.GoldenRow{
				Trigger:     contracts.OnSchedule("every 10 seconds"),
				State:       "leaf issued",
				OperationID: "issueLeaf",
				Client:      "internal/certificate.LeafClient.IssueLeaf",
				BodyType:    "application/json",
				Consumes:    []string{"certificate", "chain", "serial", "notAfter"},
				Call: func(ctx context.Context, base string, op contracts.Operation) error {
					var body struct {
						CSR string `json:"csr"`
					}
					if err := json.Unmarshal(op.Body, &body); err != nil {
						return err
					}
					c := &certificate.LeafClient{Base: base + "/certificates", HTTP: http.DefaultClient}
					leaf, err := c.IssueLeaf(ctx, body.CSR)
					if err == nil && (leaf.Certificate == "" || leaf.Chain == "" || leaf.Serial == "" || leaf.NotAfter.IsZero()) {
						err = fmt.Errorf("leaf %+v", leaf)
					}
					return err
				},
			},
		),
		contracts.MustReadGoldenMasters(t, certificatesgoldenmasters.FS, "qits-certificates-service").EventPact(t, "nodes-control-goservice",
			contracts.GoldenEvent{
				Event: tlscert.EventIssued, Scenario: "a-public-certificate-is-renewed", Listener: certificate.ListenerID,
				Consumes: []string{"kind", "serial", "names"}, Exact: []string{"kind"}, AnyLength: []string{"names"}, Handle: certificateIssued(t),
			},
			contracts.GoldenEvent{
				Event: tlscert.EventExpiring, Scenario: "a-holder-keeps-a-superseded-certificate", Listener: certificate.ListenerID,
				Consumes: []string{"kind", "serial", "currentSerial"}, Exact: []string{"kind"}, Handle: certificateExpiring(t),
			},
		),
	)
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{Pacts: append(ownPacts(t), agentcontracts.Pact(t, os.DirFS("../.."))), Excluded: map[string]string{
		"internal/agent/surroundings.Ready": "asks the health probe before a join, which is no operation, and reads only whether anything answers",
		"internal/agent.answers.back":       "asks HEAD / of the control service, which is no operation, and reads only that anything answers",
		"internal/figures.Exporter.post":    "exports OTLP metrics, as the telemetry of every service does: the protocol of OpenTelemetry. internal/figures tests what is sent and how a refusal is read",
		"internal/server.Outside.ask":       "asks this service itself through the public ingress: no operation of another service",
		"internal/agent/engine.Client.exchange": "asks the Docker of the same machine at its unix socket: Docker's own API, and no service of the platform. " +
			"internal/agent/engine/enginetest holds the client to it",
		"internal/agent/engine.Client.hijack": "hijacks Docker's unix socket on the same machine for exec and attach TTY streams: Docker's own API, " +
			"held by internal/agent/engine/enginetest",
		"internal/agent/containers/mirror.ready": "asks the mirror of the same machine whether a part is ready, and reads only the status: a probe, and no operation",
		"internal/programs.Programs.Open":        "streams GET /artifacts/daemons/{daemon}/{version} from qits-artifacts-goservice, the same getDaemon operation already covered by internal/programs.Programs.get",
	}})
}

func entityDocs(t *testing.T) entitydocs.Options {
	view := entitydocs.Domain("getNode", "listAgentPins", "listNodes")
	return entitydocs.Options{
		DSN:   pgtest.DSN(t),
		Units: []entitydocs.Unit{{Name: "nodes", Schema: "migrations"}},
		Tables: map[string]entitydocs.Marking{
			"network":                entitydocs.Domain("getAgentPeers", "join"),
			"node":                   entitydocs.Domain("getNode", "listAgentPins", "listNodes", "listSubnets", "listCleanups", "getNodeCleanup", "listCleanupRuns", "runCleanup", "listMirrors", "getNodeMirror", "listNodeImages", "listNodeVolumes", "listNodeConfigs", "listNodeSecrets", "getNodeDiskHistory"),
			"system_target":          entitydocs.Technical("the targets of qits-system that were seen, and which node each is; a node that was deleted does not come back with its target"),
			"reported_address":       view,
			"path":                   entitydocs.Domain("listNodePaths"),
			"direct_connection":      entitydocs.Domain("listDirectConnections", "putDirectConnection"),
			"suggestion":             entitydocs.Domain("listSuggestions"),
			"announcement":           entitydocs.Technical("when a suggestion was announced, for a day: a link that comes and goes is told once"),
			"untold":                 entitydocs.Technical("which nodes changed since the live stream was last told, until the next time"),
			"test":                   entitydocs.Technical("what agents measured; a test that passed shows as a suggestion"),
			"public_address":         view,
			"public_endpoint":        entitydocs.Domain("getNode", "listNodes", "createPublicEndpoint", "pinPublicEndpoint"),
			"allowed_port":           view,
			"node_resources":         entitydocs.Domain("listNodeResources"),
			"node_disk_history":      entitydocs.Domain("getNodeDiskHistory"),
			"agent_update":           entitydocs.Domain("getAgentRollout"),
			"agent_updater_question": entitydocs.Domain("getAgentRollout"),
			"agent_update_wait":      entitydocs.Domain("getAgentRollout"),
			"agent_update_behind":    entitydocs.Domain("getAgentRollout"),
			"agent_token":            entitydocs.Technical("the used tokens of agents, until they expire: each works once"),
			"service_key":            entitydocs.Technical("the key that signs the answers to joins; its public half is in every join token"),
			"join_token":             entitydocs.Technical("the hash of a one-time secret; a node shows until when its token works"),
			"join_script":            entitydocs.Technical("the immutable rendered join script of each invitation, by its SHA-256, so open invitations keep working across releases"),
			"download_key":           entitydocs.Technical("the key that signs the download keys of join tokens; the public ingress learns its public half"),
			"ended_download_key":     entitydocs.Technical("the download keys that ended before their expiry; the public ingress learns each one"),

			"workload": entitydocs.Technical("the lock and the revision of the wanted lists; an agent sees the revision that its own list last changed at"),
			// Answers have the names of secrets only. sealed and sealed_for go to the node's agent, salt and request_mac nowhere, and
			// of spec only the image and the readable environment are shown to others than the agent.
			"container":            entitydocs.Domain("getContainer", "listContainers", "getAgentContainers"),
			"container_volume":     entitydocs.Domain("getContainer", "listContainers", "listOrphans", "getAgentContainers"),
			"shared_volume":        entitydocs.Domain("getAgentContainers"),
			"allotment":            entitydocs.Domain("listAllotments"),
			"memory_turn":          entitydocs.Technical("the containers that a service below its allotment was refused for want of memory, for 3 minutes; listAllotments shows that the service waits"),
			"maintenance_window":   entitydocs.Domain("getNodeMaintenance", "getNode", "listNodes"),
			"maintenance_schedule": entitydocs.Domain("getNodeMaintenance", "listMaintenanceSchedules", "getNode", "listNodes"),
			"maintenance_stop":     entitydocs.Domain("getNodeMaintenance", "getContainer", "listContainers"),
			"maintenance_told":     entitydocs.Technical("the nodes whose maintenance was told of, so that its start and its end are told once"),
			"node_lost":            entitydocs.Technical("the nodes that were told as lost, so that each loss and each return is told once"),
			"happening":            entitydocs.Technical("the events of a node that are still to be published, and those of the last day"),
			"docker_agent":         entitydocs.Domain("getNode", "listNodes", "getAgentContainers", "listSwarms", "listSwarmVolumeNodes", "listSubnets"),
			"reported_container":   entitydocs.Domain("getContainer", "listContainers", "listOrphans"),
			"reported_volume":      entitydocs.Domain("getContainer", "listContainers", "listOrphans"),
			// The agent has blanked the secrets of the document before it left the machine.
			"container_inspect":      entitydocs.Domain("getContainer"),
			"container_usage_series": entitydocs.Domain("getContainerUsage"),
			"orphan_removal":         entitydocs.Domain("listOrphans", "getAgentContainers"),
			// As with the containers: salt and request_mac go nowhere, and of spec only the image, the memory and the readable environment are shown to
			// others than the agent.
			"swarm":          entitydocs.Domain("listSwarms", "listSwarmVolumeNodes", "listSubnets"),
			"swarm_node":     entitydocs.Domain("listSwarms", "listSwarmVolumeNodes", "getService"),
			"service":        entitydocs.Domain("getService", "listServices", "getAgentContainers"),
			"service_secret": entitydocs.Technical("the secrets of a definition, sealed once for each manager: only that manager's agent gets its box, and opens it"),
			"service_result": entitydocs.Domain("getService", "listServices", "listServiceResults"),
			// Only the generation, the caller's word and the image are shown. What it is for: rollBackService makes it the definition again.
			"service_version":        entitydocs.Domain("getService", "listServices"),
			"service_version_secret": entitydocs.Technical("the secrets of the version before, sealed as in service_secret: only an agent opens them, after a rollback"),
			"reported_service":       entitydocs.Domain("getService", "listServices", "listOrphans"),
			// The agent has blanked the secrets of the document before it left the machine.
			"service_inspect":         entitydocs.Domain("getService"),
			"unmanaged_service":       entitydocs.Domain("listSwarms"),
			"task_container":          entitydocs.Domain("getService"),
			"node_subnets":            entitydocs.Domain("listSubnets"),
			"node_cleanup":            entitydocs.Domain("listCleanups", "getNodeCleanup"),
			"cleanup_run":             entitydocs.Domain("listCleanupRuns", "runCleanup"),
			"cleanup_removal":         entitydocs.Domain("listCleanups", "getNodeCleanup"),
			"cleanup_network_removal": entitydocs.Domain("listCleanups", "getNodeCleanup"),
			"node_mirror":             entitydocs.Domain("listMirrors", "getNodeMirror", "listImagePins", "getAgentContainers"),
			"backup_store":            entitydocs.Domain("getBackup", "getNode", "listNodes", "getAgentContainers", "getAgentPeers"),
			"node_managed":            entitydocs.Domain("listNodeImages", "listNodeVolumes", "listNodeConfigs", "listNodeSecrets"),
			"removed_node_images":     entitydocs.Domain("listNodeImages", "listImagePins"),
			"mirror_client":           entitydocs.Domain("getAgentContainers"),
			"swarm_switch":            entitydocs.Domain("listSubnets", "getAgentContainers"),
			"node_share":              entitydocs.Domain("listShares", "getAgentPeers", "getAgentContainers"),
			"node_share_port":         entitydocs.Domain("listShares", "getAgentPeers", "getAgentContainers"),
			"device":                  entitydocs.Domain("getDevice", "listDevices", "getDeviceConnection", "getAgentPeers"),
			"device_entrance":         entitydocs.Domain("getDeviceEntrance", "getAgentPeers"),
			"device_entrance_lost":    entitydocs.Domain("getDeviceEntrance"),
			"deleted_person":          entitydocs.Technical("Who was deleted at qits-idp, so that nobody adds a device for them"),
			"share_use":               entitydocs.Domain("listShares", "getAgentPeers"),
			"share_use_auto":          entitydocs.Domain("listShares"),
			"service_question":        entitydocs.Technical("a definition that somebody waits to have compared, for seconds, with its secrets sealed for the agent that compares it"),
			"service_log_question":    entitydocs.Technical("the end of a swarm service's log that somebody waits for, for seconds: the lines pass through to who asked and are deleted"),
			"log_question":            entitydocs.Technical("a page of logs that somebody waits for, for seconds: the lines pass through to who asked and are deleted"),
		},
	}
}

func TestEntityDiagram(t *testing.T) { entitydocs.CheckDiagrams(t, entityDocs(t)) }

func TestEntityExposure(t *testing.T) { entitydocs.CheckExposure(t, entityDocs(t)) }
