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
	admin   = "Bearer contract-qits-admin"
	gateway = "Bearer contract-nodes-gateway"
)

// start runs the service behind a proxy that turns the callers' fixed bearers into real tokens.
func start(t *testing.T) (*testkit.Env, string) {
	t.Helper()
	env := testkit.Start(t)
	tokens := map[string]string{admin: env.Bearer(t, testkit.Admin), gateway: env.Bearer(t, testkit.Gateway)}
	target, err := url.Parse(env.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		if token, ok := tokens[r.In.Header.Get("Authorization")]; ok {
			r.Out.Header.Set("Authorization", "Bearer "+token)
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
	// platform has the relay, laptop is a node with an open port, and spare has not joined.
	network := func() {
		e.Sync(t, "platform", "laptop", "spare")
		e.Relay(t, "platform")
		e.Join(t, "platform", "platform")
		e.Join(t, "laptop", "laptop")
		e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/allowed-ports", `{"ports":[{"protocol":"tcp","port":22}]}`, nil)
	}
	return map[string]func() map[string]any{
		"nodes, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "laptop")
		},
		"a target that has not joined, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "spare")
		},
		"no such target, asked by an admin": func() map[string]any {
			network()
			return params(admin, "node", "nowhere")
		},
		"nodes, asked by the gateway": func() map[string]any {
			network()
			return params(gateway, "key", testkit.Key("laptop"))
		},
		"no joined node with this key, asked by the gateway": func() map[string]any {
			network()
			return params(gateway, "key", testkit.Key("nobody"))
		},
		"a gateway that starts for the first time": func() map[string]any { return params(gateway) },
		"another gateway key is stored":            func() map[string]any { network(); return params(gateway) },
		"a join token": func() map[string]any {
			network()
			return map[string]any{"token": e.Token(t, "spare"), "publicKey": testkit.Key("spare")}
		},
		"a join token that was used": func() map[string]any {
			network()
			token := e.Token(t, "spare")
			e.Must(t, "", "POST", "/join", map[string]any{"token": token, "publicKey": testkit.Key("spare")}, nil)
			return map[string]any{"token": token, "publicKey": testkit.Key("another")}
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
		BaseURL:   url,
		Setup:     setUp(env),
		Published: func() []string { return nil }, // the service publishes no events
	})
}

// gatewaysOwn is why no role opens the gateway's operations.
const gatewaysOwn = "only the client <env>-nodes-gateway may call it: who asks as the gateway may ask for any node"

func TestRoles(t *testing.T) {
	env, url := start(t)
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{BaseURL: url, Setup: setUp(env)},
		Authorization: func(t *testing.T, roles ...string) string {
			return "Bearer " + env.Idp.Mint(t, "caller", roles...)
		},
		Exceptions: map[string]string{
			"getGatewayIdentity": gatewaysOwn, "putGatewayIdentity": gatewaysOwn,
			"getGatewayPeers": gatewaysOwn, "getAgentPeers": gatewaysOwn,
		},
	})
}

// TestConsumerPacts verifies the pacts of every deployed consumer. There is none yet: the gateway's
// comes with qits-5012.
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
			"network":        entitydocs.Domain("getGatewayIdentity", "getGatewayPeers"),
			"node":           view,
			"public_address": view,
			"allowed_port":   view,
			"join_token":     entitydocs.Technical("the hash of a one-time secret; a node shows until when its token works"),
		},
	}
}

func TestEntityDiagram(t *testing.T) { entitydocs.CheckDiagrams(t, entityDocs(t)) }

func TestEntityExposure(t *testing.T) { entitydocs.CheckExposure(t, entityDocs(t)) }
