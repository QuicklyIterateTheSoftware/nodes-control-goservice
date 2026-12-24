// Package contracts holds the agent to the recordings of the control service: every call that it makes, and every
// refusal that it reacts to. The agent is a consumer of its own, "nodes-agent": it is installed on machines, and an
// old one goes on talking to a new service.
package contracts

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
)

// The names of the two sides.
const (
	Consumer = "nodes-agent"
	Provider = "nodes-control-goservice"
)

// laptop is the node of the recordings, and laptopKey its WireGuard public key.
const (
	audience  = "nodes-control.example.org"
	laptop    = "00000000-0000-4000-8000-000000000001"
	laptopKey = "bGFwdG9wICAgICAgICAgICAgICAgICAgICAgICAgICA="
)

// list are the fields of a peer list that the agent reads.
var list = []string{
	"version", "revision", "network.cidr", "network.mtu", "self.id", "self.name", "self.address", "self.publicKey", "self.role",
	"self.endpoints", "self.allowedPorts", "self.memoryLimitMb", "peers[].id", "peers[].name", "peers[].address", "peers[].publicKey",
	"peers[].role",
}

// swap puts the recordings' fixed text in the place of the token that the agent signed, after checking that one: a
// signed token is another one each time, and the service's own tests turn the text into a signed token again.
type swap struct {
	key  any
	text string
}

func (s *swap) RoundTrip(r *http.Request) (*http.Response, error) {
	const header = "Nodes-Agent-Token"
	if token := r.Header.Get(header); token != "" {
		_, err := jwt.Parse(token, func(*jwt.Token) (any, error) { return s.key, nil },
			jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithAudience(audience), jwt.WithSubject(laptop), jwt.WithIssuedAt(), jwt.WithExpirationRequired())
		if err != nil {
			return nil, err
		}
		r = r.Clone(r.Context())
		r.Header.Set(header, s.text)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Pact is what the agent expects of the control service. golden are the service's recordings.
func Pact(t *testing.T, golden fs.FS) contracts.ConsumerPact {
	t.Helper()
	client := func(base string, op contracts.Operation) *control.Client {
		seed := sha256.Sum256([]byte("laptop"))
		key := ed25519.NewKeyFromSeed(seed[:])
		return &control.Client{
			Base: base, Audience: audience, HTTP: &http.Client{Transport: &swap{key.Public(), op.Params["agentToken"]}},
			Now: time.Now, ID: laptop, Key: key,
		}
	}
	refused := func(err error, status int, code string) error {
		if !control.Is(err, status, code) {
			return fmt.Errorf("not refused as %d %s: %w", status, code, err)
		}
		return nil
	}
	join := func(ctx context.Context, base string, op contracts.Operation) ([]byte, error) {
		return client(base, op).Join(ctx, op.Params["token"], op.Params["publicKey"], op.Params["signingKey"])
	}
	peers := func(check func(*control.List) error) func(context.Context, string, contracts.Operation) error {
		return func(ctx context.Context, base string, op contracts.Operation) error {
			raw, _, err := client(base, op).Peers(ctx, "", 0)
			if err != nil {
				return err
			}
			l, err := control.ParseList(raw, laptopKey)
			if err != nil {
				return err
			}
			return check(l)
		}
	}
	report := func(ctx context.Context, base string, op contracts.Operation) error {
		var body control.Report // the recorded one, through the agent's own types
		if err := json.Unmarshal(op.Body, &body); err != nil {
			return err
		}
		return client(base, op).Report(ctx, body)
	}
	const (
		joinCall = "internal/agent/control.Client.Join"
		call     = "internal/agent/control.Client.once"
		one      = "nodes, asked by the agent of one"
		home     = "two nodes at one place, asked by the agent of one"
	)
	command, loop := contracts.OnCall("nodes-agent join"), contracts.OnSchedule("nodes-agent run")
	rows := []contracts.GoldenRow{
		{
			Trigger: command, State: "a join token", OperationID: "join", Client: joinCall,
			Consumes: list, // some peers there have endpoints and some have none: the row of getAgentPeers holds them
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, err := join(ctx, base, op)
				var answer struct {
					Self struct{ PublicKey string }
				}
				if err == nil {
					err = json.Unmarshal(raw, &answer)
				}
				if err == nil && answer.Self.PublicKey != op.Params["publicKey"] {
					err = fmt.Errorf("the list is not this node's: %s", raw)
				}
				return err
			},
		},
		{
			Trigger: command, State: "a join token that was used", OperationID: "join", Variant: "(refused)", Client: joinCall,
			Consumes: []string{"code", "message"}, Exact: []string{"code"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := join(ctx, base, op)
				return refused(err, 403, control.TokenRefused)
			},
		},
		{
			Trigger: loop, State: one, OperationID: "getAgentPeers", Client: call,
			Consumes: append([]string{
				"self.allowedPorts[].protocol", "self.allowedPorts[].port", "peers[].endpoints[].kind", "peers[].endpoints[].address",
				"peers[].endpoints[].port", "peers[].endpoints[].host", "peers[].direct.caller", "peers[].direct.address", "peers[].direct.port",
			}, list...),
			Exact: []string{"self.publicKey"},
			Call: peers(func(l *control.List) error {
				if len(l.Self.Ports) == 0 || len(l.Peers) == 0 || !l.Peers[0].Gateway || len(l.Peers[0].Endpoints) == 0 || l.Peers[0].Direct == nil {
					return fmt.Errorf("read as %+v", l)
				}
				return nil
			}),
		},
		// Missing: a list with a test. The peers of the recording have different fields, which the kit cannot express;
		// it needs one where every peer has a test. TestTheRecordedListIsRead reads the recording meanwhile.
		{
			Trigger: loop, State: "a node that was removed, asked by its agent", OperationID: "getAgentPeers", Variant: "(refused)", Client: call,
			Consumes: []string{"code", "message"}, Exact: []string{"code"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, _, err := client(base, op).Peers(ctx, "", 0)
				return refused(err, 401, control.AgentRefused)
			},
		},
		{Trigger: loop, State: one, OperationID: "putAgentReport", Client: call, Call: report},
		{Trigger: loop, State: home, OperationID: "putAgentReport", Variant: "(with a test)", Client: call, Call: report},
	}
	for i := range rows {
		if rows[i].Client == call {
			rows[i].RequestHeaders = map[string]string{"Nodes-Agent-Token": "{agentToken}"}
		}
	}
	return contracts.MustReadGoldenMasters(t, golden, Provider).Pact(t, Consumer, nil, rows...)
}
