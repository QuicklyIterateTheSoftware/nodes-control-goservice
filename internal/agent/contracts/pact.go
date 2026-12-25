// Package contracts holds the agent to the recordings of the control service: every call that it makes, and every
// refusal that it reacts to. The agent is a consumer of its own, "nodes-agent": it is installed on machines, and an
// old one goes on talking to a new service.
package contracts

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"slices"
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
	now  func() time.Time
}

func (s *swap) RoundTrip(r *http.Request) (*http.Response, error) {
	const header = "Nodes-Agent-Token"
	if token := r.Header.Get(header); token != "" {
		_, err := jwt.Parse(token, func(*jwt.Token) (any, error) { return s.key, nil },
			jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithAudience(audience), jwt.WithSubject(laptop), jwt.WithIssuedAt(), jwt.WithTimeFunc(s.now), jwt.WithExpirationRequired())
		if err != nil {
			return nil, err
		}
		r = r.Clone(r.Context())
		r.Header.Set(header, s.text)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// signer signs the answer to a join, as the service does: no recording can have that.
type signer struct {
	http.RoundTripper
	key ed25519.PrivateKey
}

func (s *signer) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := r.GetBody()
	if err != nil {
		return nil, err
	}
	asked, _ := io.ReadAll(body)
	res, err := s.RoundTripper.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	answer, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(answer))
	one, two := sha256.Sum256(asked), sha256.Sum256(answer)
	res.Header.Set("Answer-Signature", base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.key, slices.Concat([]byte("nodes join\n"), one[:], two[:]))))
	return res, err
}

// Pact is what the agent expects of the control service. golden are the service's recordings.
func Pact(t *testing.T, golden fs.FS) contracts.ConsumerPact {
	t.Helper()
	client := func(base string, op contracts.Operation) *control.Client {
		seed := sha256.Sum256([]byte("laptop"))
		key := ed25519.NewKeyFromSeed(seed[:])
		c := &control.Client{Base: base, Audience: audience, Now: time.Now, ID: laptop, Key: key}
		c.HTTP = &http.Client{Transport: &swap{key.Public(), op.Params["agentToken"], func() time.Time { return time.Now().Add(c.Skew()) }}}
		return c
	}
	refused := func(err error, status int, code string) error {
		if !control.Is(err, status, code) {
			return fmt.Errorf("not refused as %d %s: %w", status, code, err)
		}
		var r *control.Refusal
		if errors.As(err, &r); status == http.StatusTooManyRequests && r.RetryAfter == 0 {
			return errors.New("not read when to come back")
		}
		return nil
	}
	join := func(ctx context.Context, base string, op contracts.Operation) ([]byte, error) {
		key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		c := client(base, op)
		c.HTTP = &http.Client{Transport: &signer{c.HTTP.Transport, key}}
		return c.Join(ctx, op.Params["token"], key.Public().(ed25519.PublicKey), op.Params["publicKey"], op.Params["signingKey"])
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
	resources := func(ctx context.Context, base string, op contracts.Operation) error {
		var body control.Resources // the recorded one, through the agent's own types
		if err := json.Unmarshal(op.Body, &body); err != nil {
			return err
		}
		return client(base, op).Resources(ctx, body)
	}
	const (
		joinCall = "internal/agent/control.Client.Join"
		call     = "internal/agent/control.Client.once"
		one      = "nodes, asked by the agent of one"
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
			Trigger: loop, State: one, OperationID: "getAgentPeers", Client: call, ReadsHeaders: []string{"ETag"},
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
		{
			Trigger: loop, State: "a node at the place of its gateway, asked by the agent of the node", OperationID: "getAgentPeers", Variant: "(with a test)",
			Client: call, ReadsHeaders: []string{"ETag"}, Exact: []string{"self.publicKey"},
			Consumes: append([]string{"peers[].endpoints", "peers[].test.addresses[]", "peers[].test.port"}, list...),
			Call: peers(func(l *control.List) error {
				if len(l.Peers) == 0 || l.Peers[0].Test == nil {
					return fmt.Errorf("no test in %+v", l)
				}
				return nil
			}),
		},
		{
			Trigger: loop, State: one + " that has the list already", OperationID: "getAgentPeers", Variant: "(unchanged)", Client: call,
			RequestHeaders: map[string]string{"If-None-Match": "{etag}"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, etag, err := client(base, op).Peers(ctx, op.Params["etag"], control.MaxWait)
				if err == nil && (raw != nil || etag != op.Params["etag"]) {
					err = fmt.Errorf("a new list: %s", raw)
				}
				return err
			},
		},
		{Trigger: loop, State: one, OperationID: "putAgentReport", Client: call, Call: report},
		{Trigger: loop, State: "two nodes at one place, asked by the agent of one", OperationID: "putAgentReport", Variant: "(with a test)", Client: call, Call: report},
		{Trigger: loop, State: one, OperationID: "putAgentResources", Client: call, Call: resources},
	}

	for _, r := range []struct {
		state  string
		status int
		code   string
	}{
		{"a join token, and a key that is none", 400, control.InvalidRequest},
		{"a join token that was used", 403, control.TokenRefused},
		{"a join token, and keys that another node has", 409, control.KeyInUse},
		{"too many joins", 429, control.RateLimited},
		{"a join token, and no free address", 503, control.NetworkFull},
		{"a join while the service has no database", 503, control.Unavailable},
	} {
		row := refusal(r.state, r.status, r.code)
		row.Trigger, row.OperationID, row.Client, row.Variant = command, "join", joinCall, "("+r.code+")"
		row.Call = func(ctx context.Context, base string, op contracts.Operation) error {
			_, err := join(ctx, base, op)
			return refused(err, r.status, r.code)
		}
		rows = append(rows, row)
	}
	for _, r := range []struct {
		state  string
		status int
		code   string
	}{
		{"a node that was removed, asked by its agent", 401, control.AgentRefused},
		{one + " whose clock is ten minutes slow", 401, control.ClockSkew},
		{one + " with a token that was used", 401, control.TokenReplayed},
		{"nodes, asked too often by the agent of one", 429, control.RateLimited},
		{one + " with wrong values", 400, control.InvalidRequest},
	} {
		for _, operation := range []string{"getAgentPeers", "putAgentReport", "putAgentResources"} {
			if r.status == 400 && operation == "getAgentPeers" {
				continue
			}
			row := refusal(r.state, r.status, r.code)
			row.Trigger, row.OperationID, row.Client, row.Variant = loop, operation, call, "("+r.code+")"
			row.Call = func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(base, op), error(nil)
				switch operation {
				case "getAgentPeers":
					_, _, err = c.Peers(ctx, "", 0)
				case "putAgentReport":
					err = report(ctx, base, op)
				default:
					err = resources(ctx, base, op)
				}
				if r.code == control.ClockSkew && operation == "getAgentPeers" && c.Skew() == 0 {
					return fmt.Errorf("the service's time was not read: %w", err)
				}
				return refused(err, r.status, r.code)
			}
			rows = append(rows, row)
		}
	}
	for i := range rows {
		if rows[i].Client == call {
			if rows[i].RequestHeaders == nil {
				rows[i].RequestHeaders = map[string]string{}
			}
			rows[i].RequestHeaders["Nodes-Agent-Token"] = "{agentToken}"
		}
	}
	return contracts.MustReadGoldenMasters(t, golden, Provider).Pact(t, Consumer, nil, rows...)
}

// refusal is what the agent reads of one.
func refusal(state string, status int, code string) contracts.GoldenRow {
	row := contracts.GoldenRow{State: state, Consumes: []string{"code", "message"}, Exact: []string{"code"}}
	if status == http.StatusTooManyRequests {
		row.ReadsHeaders = []string{"Retry-After"}
	}
	if code == control.ClockSkew {
		row.Consumes = append(row.Consumes, "serverTime")
	}
	return row
}
