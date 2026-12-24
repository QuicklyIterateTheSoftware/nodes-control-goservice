// Package contracts_test holds the service to what it promises (docs/openapi.yml, golden-masters/,
// the deployed consumers' pacts) and to what it needs of others (pacts/).
package contracts_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"

	"qits.wohlben.eu/nodes-control-goservice/internal/bus"
	"qits.wohlben.eu/nodes-control-goservice/internal/certificate"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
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
	systemgoldenmasters "qits.wohlben.eu/qits-system-golden-masters"
)

func TestMain(m *testing.M) {
	contracts.RoleFindingsFail = true
	testkit.Main(m)
}

// The callers of the golden masters. Their bearers are fixed texts, so that consumers can name them.
const (
	admin = "Bearer contract-qits-admin"
	// agent stands for a token that the agent of the node laptop signs.
	agent = "contract-agent-of-laptop"
)

// start runs the service behind a proxy that turns the callers' fixed texts into real tokens. An
// agent's token works once, so each call gets a new one.
func start(t *testing.T) (*testkit.Env, string) {
	t.Helper()
	env := testkit.Start(t)
	token := env.Bearer(t, testkit.Admin)
	target, err := url.Parse(env.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		if r.In.Header.Get("Authorization") == admin {
			r.Out.Header.Set("Authorization", "Bearer "+token)
		}
		if r.In.Header.Get("Nodes-Agent-Token") == agent {
			r.Out.Header.Set("Nodes-Agent-Token", testkit.Sign(t, "laptop", env.Claims(testkit.ID(2))))
		}
	}})
	t.Cleanup(srv.Close)
	return env, srv.URL
}

// states are the provider states of the golden masters: what each sets up, and its params.
func states(t *testing.T, e *testkit.Env) map[string]func() map[string]any {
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
	return map[string]func() map[string]any{
		"two nodes at one place, asked by the agent of one": func() map[string]any {
			home()
			return map[string]any{"agentToken": agent}
		},
		"a suggested direct connection, asked by an admin": func() map[string]any {
			home()
			body := testkit.ReportBody(27812, []string{"192.168.1.20"})
			body["tests"] = []any{map[string]any{"peer": testkit.ID(3), "address": "192.168.1.5", "port": 27812, "roundTripMicros": 850, "testedAt": e.Clock.Now()}}
			e.Must(t, "", "PUT", "/nodes/api/agent/report", body, nil, e.Agent(t, testkit.ID(2), "laptop")...)
			var made []struct{ ID string }
			e.Must(t, testkit.Admin, "GET", "/nodes/api/suggestions", nil, &made)
			return params(admin, "suggestion", made[0].ID)
		},
		"nodes, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "laptop", "other", "platform", "address", "192.168.1.5")
		},
		"a target that has not joined, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "spare")
		},
		"no such target, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "nowhere")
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
}

func setUp(env *testkit.Env) func(*testing.T, string) map[string]any {
	return func(t *testing.T, state string) map[string]any {
		t.Helper()
		enter, ok := states(t, env)[state]
		if !ok {
			t.Fatalf("no provider state %q", state)
		}
		env.Reset(t)
		return enter()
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
	contracts.CheckGoldenMasters(t, contracts.GoldenOptions{
		BaseURL: url,
		Setup:   setUp(env),
		Published: func() (names []string) {
			for _, event := range env.Events.Take() {
				names = append(names, event.Name)
			}
			return names
		},
	})
}

func TestRoles(t *testing.T) {
	env, url := start(t)
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{BaseURL: url, Setup: setUp(env)},
		Authorization: func(t *testing.T, roles ...string) string {
			return "Bearer " + env.Idp.Mint(t, "caller", roles...)
		},
	})
}

// TestConsumerPacts verifies the pacts of every deployed consumer. There is none yet: the
// agent's comes with it.
func TestConsumerPacts(t *testing.T) {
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
	contracts.Verify(t, contracts.Options{Request: provider.VerifyRequest{ProviderBaseURL: url, StateHandlers: handlers}})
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
	exists := func(want bool) func(context.Context, *system.Client, contracts.Operation) error {
		return func(ctx context.Context, c *system.Client, op contracts.Operation) error {
			id := op.Params["targetId"]
			if id == "" {
				id = op.Params["target"]
			}
			got, err := c.Exists(ctx, id)
			if err == nil && got != want {
				err = fmt.Errorf("the target %s exists: %t", id, got)
			}
			return err
		}
	}
	list := row("a declared target", "listTargets", func(ctx context.Context, c *system.Client, _ contracts.Operation) error {
		got, err := c.Targets(ctx)
		if err == nil && (len(got) == 0 || got[0].ID == "" || got[0].Name == "") {
			err = fmt.Errorf("targets %+v", got)
		}
		return err
	}, "$[*].id", "$[*].name")

	return []contracts.ConsumerPact{
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{
			Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint, Grant: auth.PactGrant,
			IntrospectToken: auth.PactIntrospectToken, IntrospectSession: auth.PactIntrospectSession,
		}),
		contracts.CertificatesPact(t, certificatesgoldenmasters.FS, contracts.CertificatesCalls{Fetch: tlscert.PactFetch}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish: eventstream.PactPublish, Body: eventstream.PactEventBody, Newest: eventstream.PactNewest,
			After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
			Listeners: []contracts.CatchUpListener{
				{ConsumerID: bus.DeletedConsumerID, Names: []string{bus.TargetDeleted}, ReplayFromEpoch: true},
				{ConsumerID: bus.RenamedConsumerID, Names: []string{bus.TargetRenamed}},
				{ConsumerID: certificate.ListenerID, Names: certificate.Events},
			},
		}),
		contracts.MustReadGoldenMasters(t, systemgoldenmasters.FS, "qits-system-goservice").Pact(t, "nodes-control-goservice", nil,
			list,
			row("a declared target", "getTarget", exists(true), "id"),
			row("no target of that name", "getTarget", exists(false), "message"),
		),
	}
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{Pacts: ownPacts(t)})
}

func entityDocs(t *testing.T) entitydocs.Options {
	view := entitydocs.Domain("getNode", "listNodes")
	return entitydocs.Options{
		DSN:   pgtest.DSN(t),
		Units: []entitydocs.Unit{{Name: "nodes", Schema: "migrations"}},
		Tables: map[string]entitydocs.Marking{
			"network":           entitydocs.Domain("getAgentPeers", "join"),
			"node":              view,
			"reported_address":  view,
			"path":              entitydocs.Domain("listNodePaths"),
			"direct_connection": entitydocs.Domain("listDirectConnections", "putDirectConnection"),
			"suggestion":        entitydocs.Domain("listSuggestions"),
			"announcement":      entitydocs.Technical("when a suggestion was announced, for a day: a link that comes and goes is told once"),
			"test":              entitydocs.Technical("what agents measured; a test that passed shows as a suggestion"),
			"public_address":    view,
			"allowed_port":      view,
			"agent_token":       entitydocs.Technical("the used tokens of agents, until they expire: each works once"),
			"join_token":        entitydocs.Technical("the hash of a one-time secret; a node shows until when its token works"),
		},
	}
}

func TestEntityDiagram(t *testing.T) { entitydocs.CheckDiagrams(t, entityDocs(t)) }

func TestEntityExposure(t *testing.T) { entitydocs.CheckExposure(t, entityDocs(t)) }
