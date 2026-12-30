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
	"strings"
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
		if err := json.Unmarshal([]byte(op.Example(string(op.Body))), &body); err != nil {
			return err
		}
		return client(base, op).Report(ctx, body)
	}
	updates := func(state string) func(context.Context, string, contracts.Operation) error {
		return func(ctx context.Context, base string, op contracts.Operation) error {
			var body control.UpdateQuestion
			if err := json.Unmarshal([]byte(op.Example(string(op.Body))), &body); err != nil {
				return err
			}
			a, err := client(base, op).Update(ctx, body)
			if err == nil && (a.State != state || (a.Offer != nil) != (state == "install") || (a.Reason != "") != (state == "wait")) {
				err = fmt.Errorf("read as %+v", a)
			}
			return err
		}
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
	command, loop, docker := contracts.OnCall("nodes-agent join"), contracts.OnSchedule("nodes-agent run"), contracts.OnSchedule("nodes-agent docker")
	updater := contracts.OnSchedule("nodes-agent update")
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
		{
			Trigger: loop, State: "a trial of a shared network, asked by the agent of the node", OperationID: "getAgentPeers", Variant: "(with a use)",
			Client: call, ReadsHeaders: []string{"ETag"}, Exact: []string{"self.publicKey"},
			Consumes: append([]string{"self.uses[].subnet", "self.uses[].state", "self.uses[].id", "self.uses[].seconds", "peers[].shares[].subnet", "peers[].shares[].check", "peers[].endpoints"}, list...),
			Call: peers(func(l *control.List) error {
				if len(l.Self.Uses) != 1 || l.Self.Uses[0].On || l.Self.Uses[0].Time == 0 {
					return fmt.Errorf("no trial in %+v", l)
				}
				if by, share := l.Sharer(l.Self.Uses[0].Subnet); by == nil || !share.Check.IsValid() {
					return fmt.Errorf("nobody shares it in %+v", l)
				}
				return nil
			}),
		},
		{
			Trigger: loop, State: "a node that shares a network, asked by its agent", OperationID: "getAgentPeers", Variant: "(with a share)",
			Client: call, ReadsHeaders: []string{"ETag"}, Exact: []string{"self.publicKey"},
			Consumes: append([]string{"self.shares[].network", "self.shares[].subnet", "self.shares[].users", "peers[].endpoints"}, list...),
			Call: peers(func(l *control.List) error {
				if len(l.Self.Shares) != 1 || l.Self.Shares[0].Network == "" {
					return fmt.Errorf("no share in %+v", l)
				}
				return nil
			}),
		},
		{
			Trigger: loop, State: "an entrance for devices, asked by the agent of its node", OperationID: "getAgentPeers", Variant: "(with a device)",
			Client: call, ReadsHeaders: []string{"ETag"}, Exact: []string{"self.publicKey"},
			Consumes: append([]string{"self.devices[].id", "self.devices[].address", "self.devices[].publicKey", "peers[].endpoints"}, list...),
			Call: peers(func(l *control.List) error {
				if len(l.Self.Devices) != 1 {
					return fmt.Errorf("no device in %+v", l)
				}
				return nil
			}),
		},
		{Trigger: loop, State: one, OperationID: "putAgentReport", Client: call, Call: report},
		{Trigger: loop, State: "an entrance for devices, asked by the agent of its node", OperationID: "putAgentReport", Variant: "(with a device)", Client: call, Call: report},
		{Trigger: loop, State: "a trial of a shared network, asked by the agent of the node", OperationID: "putAgentReport", Variant: "(with a use)", Client: call, Call: report},
		{Trigger: loop, State: "a node that shares a network, asked by its agent", OperationID: "putAgentReport", Variant: "(with a share)", Client: call, Call: report},
		{Trigger: loop, State: "two nodes at one place, asked by the agent of one", OperationID: "putAgentReport", Variant: "(with a test)", Client: call, Call: report},
		{Trigger: loop, State: one, OperationID: "putAgentResources", Client: call, Call: resources},
		{
			Trigger: updater, State: "a new release of the agent, asked by the updater of a node", OperationID: "askOwnAgentUpdate", Variant: "(install)", Client: call,
			Consumes: []string{"state", "version", "build", "sha256", "offeredAt"}, Exact: []string{"state"}, Call: updates("install"),
		},
		{
			Trigger: updater, State: "a new release of the agent that another node installs first, asked by the updater of a node", OperationID: "askOwnAgentUpdate", Variant: "(wait)",
			Client: call, Consumes: []string{"state", "reason"}, Exact: []string{"state"}, Call: updates("wait"),
		},
		{
			Trigger: updater, State: "the newest agent, asked by the updater of a node", OperationID: "askOwnAgentUpdate", Variant: "(current)", Client: call,
			Consumes: []string{"state"}, Exact: []string{"state"}, Call: updates("current"),
		},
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
		for _, operation := range []string{"getAgentPeers", "putAgentReport", "putAgentResources", "askOwnAgentUpdate"} {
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
				case "askOwnAgentUpdate":
					err = updates("")(ctx, base, op)
				default:
					err = resources(ctx, base, op)
				}
				if r.code == control.ClockSkew && operation == "getAgentPeers" && c.Skew() == 0 {
					return fmt.Errorf("the service's time was not read: %w", err)
				}
				return refused(err, r.status, r.code)
			}
			if operation == "askOwnAgentUpdate" {
				row.Trigger = updater
			}
			rows = append(rows, row)
		}
	}
	// The download has no token. The recordings do not have the program itself, which the updater compares with the offer.
	for _, r := range []struct {
		state  string
		status int
	}{{"a release of the agent", 200}, {"a release of the agent, downloaded too often", 429}, {"no release of the agent", 503}} {
		rows = append(rows, contracts.GoldenRow{
			Trigger: updater, State: r.state, OperationID: "getAgentProgram", Client: "internal/agent/control.Client.Program",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				err := client(base, op).Program(ctx, "linux-amd64", io.Discard)
				if refusal := (&control.Refusal{}); r.status != 200 && (!errors.As(err, &refusal) || refusal.Status != r.status) {
					return fmt.Errorf("read as %w", err)
				} else if r.status != 200 {
					return nil
				}
				return err
			},
		})
	}
	rows = append(rows, containerRows(docker, call, client, refused)...)
	for i := range rows {
		if rows[i].Client == call || rows[i].Client == "internal/agent/control.Client.openTerminalOnce" {
			if rows[i].RequestHeaders == nil {
				rows[i].RequestHeaders = map[string]string{}
			}
			rows[i].RequestHeaders["Nodes-Agent-Token"] = "{agentToken}"
		}
	}
	return contracts.MustReadGoldenMasters(t, golden, Provider).Pact(t, Consumer, nil, rows...)
}

// managerNode is the node of the recorded lists of services and of a new swarm. It is in no param of those states.
const managerNode = "00000000-0000-4000-8000-000000000002"

// askedNode is that of the recorded question about a definition.
const askedNode = "00000000-0000-4000-8000-000000000003"

// inspectHash is the hash of the recorded inspect document.
const inspectHash = "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"

// containerRows are the calls of the agent's second process, which has the containers and, on the acting manager, the swarm services.
func containerRows(trigger contracts.Trigger, call string, client func(string, contracts.Operation) *control.Client, refused func(error, int, string) error) []contracts.GoldenRow {
	// The recorded bodies go through the agent's own types. They name params of the state.
	report := func(ctx context.Context, base string, op contracts.Operation) (control.Inspects, error) {
		var body control.ContainersReport
		if err := json.Unmarshal([]byte(op.Example(string(op.Body))), &body); err != nil {
			return control.Inspects{}, err
		}
		if !body.Directories { // this agent always says so
			return control.Inspects{}, errors.New("the recorded report does not say that the agent can mount directories")
		}
		return client(base, op).PutContainersReport(ctx, body)
	}
	inspect := func(hash string) func(context.Context, string, contracts.Operation) error {
		return func(ctx context.Context, base string, op contracts.Operation) error {
			return client(base, op).PutInspect(ctx, op.Params["container"], hash, []byte(op.Example(string(op.Body))))
		}
	}
	serviceInspect := func(hash string) func(context.Context, string, contracts.Operation) error {
		return func(ctx context.Context, base string, op contracts.Operation) error {
			return client(base, op).PutServiceInspect(ctx, op.Params["service"], hash, []byte(op.Example(string(op.Body))))
		}
	}
	logs := func(ctx context.Context, base string, op contracts.Operation) error {
		var body control.LogAnswer
		if err := json.Unmarshal(op.Body, &body); err != nil {
			return err
		}
		return client(base, op).PutLogs(ctx, op.Params["question"], body)
	}
	comparison := func(ctx context.Context, base string, op contracts.Operation) error {
		var body control.ServiceComparison
		if err := json.Unmarshal(op.Body, &body); err != nil {
			return err
		}
		return client(base, op).PutComparison(ctx, op.Params["question"], body)
	}
	serviceLogs := func(ctx context.Context, base string, op contracts.Operation) error {
		var body control.ServiceLogAnswer
		if err := json.Unmarshal(op.Body, &body); err != nil {
			return err
		}
		return client(base, op).PutServiceLogs(ctx, op.Params["question"], body)
	}
	usage := func(ctx context.Context, base string, op contracts.Operation) error {
		var body control.ContainersUsage
		if err := json.Unmarshal([]byte(op.Example(string(op.Body))), &body); err != nil {
			return err
		}
		// The serverTime of the recordings: the times of a report move with what a clock-skew tells, and the recorded body has to be the one sent.
		c, recorded := client(base, op), func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
		c.Now, c.HTTP.Transport.(*swap).now = recorded, recorded
		return c.PutContainersUsage(ctx, body)
	}
	const (
		theirs          = "containers, asked by the agent of their node"
		manager         = "services, asked by the agent of their manager"
		swarm           = "a switch to a swarm, asked by the agent of the node"
		unused          = "a node with unused images, asked by its agent"
		cleanupRun      = "a clean-up that was asked for, asked by the agent of its node"
		mirrored        = "a node whose mirror its agent has, asked by its agent"
		builder         = "a builder of images, asked by the agent of its node"
		asked           = "a question about a definition, asked by the agent of the manager"
		askedServiceLog = "a question about service logs, asked by the agent of the manager"
	)
	rows := []contracts.GoldenRow{
		{
			State: theirs, OperationID: "getAgentContainers", ReadsHeaders: []string{"ETag"},
			// That the network has the node's id is checked by ParseWanted.
			Consumes: []string{"version", "revision", "network", "containers", "services", "removals", "logs"},
			Exact:    []string{"version"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, etag, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, laptop)
				if err != nil {
					return err
				}
				if etag == "" || len(l.Containers) != 1 || len(l.Services) != 0 || len(l.Removals) != 1 || len(l.Logs) != 1 || l.Logs[0].Cursor == nil {
					return fmt.Errorf("read as %+v", l)
				}
				if c := l.Containers[0]; c.Sealed == nil || c.SealedFor == nil || len(c.SecretNames) != 1 || len(c.Spec.Volumes) != 1 || len(c.Spec.SharedVolumes) != 1 {
					return fmt.Errorf("the container is read as %+v", c)
				}
				if d := l.Containers[0].Spec.Directories; len(d) != 1 || !strings.HasPrefix(d[0].Source, "/srv/") || d[0].Path == "" || !d[0].Create {
					return fmt.Errorf("its directories are read as %+v", d)
				}
				return nil
			},
		},
		{
			State: builder, OperationID: "getAgentContainers", Variant: "(with tmpfs, swap and the process sandbox)", ReadsHeaders: []string{"ETag"},
			Consumes: []string{"version", "revision", "network", "services", "removals", "logs", "containers"},
			Exact:    []string{"version"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, _, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, op.Params["node"])
				if err != nil {
					return err
				}
				if len(l.Containers) != 1 {
					return fmt.Errorf("read as %+v", l)
				}
				if s := l.Containers[0].Spec; !s.ProcessSandbox || s.SwapMb == 0 || len(s.Tmpfs) != 1 || s.Tmpfs[0].SizeMb == 0 {
					return fmt.Errorf("the container is read as %+v", s)
				}
				return nil
			},
		},
		{
			State: builder, OperationID: "putAgentContainers", Variant: "(with abilities)", Consumes: []string{"inspect", "inspectServices"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				var body control.ContainersReport
				if err := json.Unmarshal(op.Body, &body); err != nil {
					return err
				}
				if !slices.Equal(body.Abilities, control.ContainerAbilities()) {
					return fmt.Errorf("the recorded report has the abilities %q, and this agent says %q", body.Abilities, control.ContainerAbilities())
				}
				_, err := report(ctx, base, op)
				return err
			},
		},
		{
			State: "a node that shares a network, asked by its agent", OperationID: "getAgentContainers", Variant: "(with a share)", ReadsHeaders: []string{"ETag"},
			Consumes: []string{"version", "revision", "network", "containers", "services", "removals", "logs", "shares[].network", "shares[].subnet", "shares[].ports", "shares[].dns"},
			Exact:    []string{"version"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, _, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, laptop)
				if err == nil && (len(l.Shares) != 1 || l.Shares[0].Network == "" || len(l.Shares[0].Ports) == 0 || l.Shares[0].DNS == "") {
					err = fmt.Errorf("read as %+v", l)
				}
				return err
			},
		},
		{
			State: theirs + " that has the list already", OperationID: "getAgentContainers", Variant: "(unchanged)", ReadsHeaders: []string{"ETag"},
			RequestHeaders: map[string]string{"If-None-Match": "{etag}"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, etag, err := client(base, op).Containers(ctx, op.Params["etag"], control.MaxWait)
				if err == nil && (raw != nil || etag != op.Params["etag"]) {
					err = fmt.Errorf("a new list: %s", raw)
				}
				return err
			},
		},
		{
			State: theirs, OperationID: "putAgentContainers", Consumes: []string{"inspect", "inspectServices"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				ids, err := report(ctx, base, op)
				if err == nil && (!slices.Equal(ids.Containers, []string{op.Params["container"]}) || len(ids.Services) != 0) {
					err = fmt.Errorf("asked for the inspect documents of %q", ids)
				}
				return err
			},
		},
		{State: theirs, OperationID: "putAgentContainerInspect", RequestHeaders: map[string]string{control.InspectHash: inspectHash}, Call: inspect(inspectHash)},
		{State: theirs, OperationID: "putAgentContainerUsage", Call: usage},
		{State: theirs, OperationID: "putAgentContainerLogs", Call: logs},
		{State: asked, OperationID: "putAgentServiceComparison", Call: comparison},
		{State: askedServiceLog, OperationID: "putAgentServiceLogs", Call: serviceLogs},
		{
			State: askedServiceLog, OperationID: "getAgentContainers", Variant: "(with service logs)", ReadsHeaders: []string{"ETag"},
			Consumes: []string{"version", "revision", "network", "containers", "services", "removals", "logs", "serviceLogs[].id", "serviceLogs[].service", "serviceLogs[].task", "serviceLogs[].limit"},
			Exact:    []string{"version"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, _, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, askedNode)
				if err == nil && (len(l.ServiceLogs) != 1 || l.ServiceLogs[0].ID != op.Params["question"] || l.ServiceLogs[0].Service != op.Params["service"] || l.ServiceLogs[0].Limit != 200) {
					err = fmt.Errorf("read as %+v", l)
				}
				return err
			},
		},
		{
			State: asked, OperationID: "getAgentContainers", Variant: "(with a comparison)", ReadsHeaders: []string{"ETag"},
			Consumes: []string{"version", "revision", "network", "containers", "services", "removals", "logs", "comparisons[].id", "comparisons[].service"},
			Exact:    []string{"version"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, _, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, askedNode)
				if err == nil && (len(l.Comparisons) != 1 || l.Comparisons[0].ID != op.Params["question"] || l.Comparisons[0].Service.Sealed == nil) {
					err = fmt.Errorf("read as %+v", l)
				}
				return err
			},
		},
		{
			State: manager, OperationID: "getAgentContainers", ReadsHeaders: []string{"ETag"},
			Consumes: []string{"version", "revision", "network", "containers", "services", "removals", "logs",
				"cleanup.remove", "cleanup.unusedForSeconds", "cleanup.imagePrefixes[]", "cleanup.registryPrefix", "cleanup.networks[]"},
			Exact: []string{"version"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, etag, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, managerNode)
				if err != nil {
					return err
				}
				if etag == "" || len(l.Services) != 1 || len(l.Removals) != 1 || l.Removals[0].Kind != control.RemoveService {
					return fmt.Errorf("read as %+v", l)
				}
				if l.Cleanup == nil || !slices.Contains(l.Cleanup.Networks, "example-net") {
					return fmt.Errorf("the cleanup is read as %+v", l.Cleanup)
				}
				w := l.Services[0]
				if w.Definition == nil || w.Definition.Health == nil || len(w.Definition.SecretFiles) != 1 || w.Sealed == nil || w.SealedFor == nil || len(w.SecretNames) != 1 ||
					len(w.DataNodes) != 1 || w.Replicas == nil || !w.Begun || w.Settled || w.Recreate {
					return fmt.Errorf("the service is read as %+v", w)
				}
				return nil
			},
		},
		{
			State: manager, OperationID: "putAgentContainers", Consumes: []string{"inspect", "inspectServices"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				ids, err := report(ctx, base, op)
				if err == nil && (len(ids.Containers) != 0 || !slices.Equal(ids.Services, []string{op.Params["service"]})) {
					err = fmt.Errorf("asked for the inspect documents of %q", ids)
				}
				return err
			},
		},
		{
			State: swarm, OperationID: "getAgentContainers", ReadsHeaders: []string{"ETag"},
			Consumes: []string{"version", "revision", "network", "containers", "services", "removals", "logs", "newSwarm.id", "newSwarm.subnet", "newSwarm.networkSize"},
			Exact:    []string{"version"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, _, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, managerNode)
				if err == nil && (l.NewSwarm == nil || l.NewSwarm.ID != op.Params["switch"]) {
					err = fmt.Errorf("read as %+v", l)
				}
				return err
			},
		},
		{
			State: swarm, OperationID: "putAgentContainers", Consumes: []string{"inspect", "inspectServices"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := report(ctx, base, op)
				return err
			},
		},
		{
			State: unused, OperationID: "getAgentContainers", Variant: "(cleanup)", ReadsHeaders: []string{"ETag"},
			Consumes: []string{"version", "revision", "network", "containers", "services", "removals", "logs",
				"cleanup.remove", "cleanup.unusedForSeconds", "cleanup.imagePrefixes[]", "cleanup.registryPrefix"},
			Exact: []string{"version"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, _, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, laptop)
				if err != nil {
					return err
				}
				// ParseWanted gives none when anything in it is not right.
				if c := l.Cleanup; c == nil || c.Remove || c.RegistryPrefix == "" {
					return fmt.Errorf("the cleanup is read as %+v", c)
				}
				return nil
			},
		},
		{
			State: unused, OperationID: "putAgentContainers", Variant: "(cleanup)", Consumes: []string{"inspect", "inspectServices"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := report(ctx, base, op)
				return err
			},
		},
		{
			State: cleanupRun, OperationID: "getAgentContainers", Variant: "(with a clean-up that was asked for)", ReadsHeaders: []string{"ETag"},
			Consumes: []string{"version", "revision", "network", "containers", "services", "removals", "logs",
				"cleanup.remove", "cleanup.unusedForSeconds", "cleanup.imagePrefixes[]", "cleanup.run.id", "cleanup.run.remove", "cleanup.run.unusedForSeconds"},
			Exact: []string{"version"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, _, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, laptop)
				if err == nil && (l.Cleanup == nil || l.Cleanup.Run == nil || l.Cleanup.Run.ID != op.Params["run"] || !l.Cleanup.Run.Remove) {
					err = fmt.Errorf("the cleanup is read as %+v", l.Cleanup)
				}
				return err
			},
		},
		{
			State: cleanupRun, OperationID: "putAgentContainers", Variant: "(with a clean-up that was asked for)", Consumes: []string{"inspect", "inspectServices"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := report(ctx, base, op)
				return err
			},
		},
		{
			State: mirrored, OperationID: "getAgentContainers", Variant: "(mirror)", ReadsHeaders: []string{"ETag"},
			Consumes: []string{"version", "revision", "network", "containers", "services", "removals", "logs", "mirror.manager", "mirror.image", "mirror.environment",
				"mirror.secretNames[]", "mirror.sealed", "mirror.sealedFor", "mirror.resets.git", "mirror.resets.packages", "mirror.resets.images"},
			Exact: []string{"version", "mirror.manager"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, _, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, laptop)
				if err != nil {
					return err
				}
				// ParseWanted gives none when anything in it is not right.
				if m := l.Mirror; m == nil || m.Manager != control.MirrorAgent || m.Sealed == nil {
					return fmt.Errorf("the mirror is read as %+v", m)
				}
				return nil
			},
		},
		{
			State: mirrored, OperationID: "putAgentContainers", Variant: "(mirror)", Consumes: []string{"inspect", "inspectServices"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := report(ctx, base, op)
				return err
			},
		},
		{
			State: "a node with managed platform objects, asked by its agent", OperationID: "putAgentContainers", Variant: "(managed)", Consumes: []string{"inspect", "inspectServices"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := report(ctx, base, op)
				return err
			},
		},
		{
			State: "a node with a pending terminal, asked by its agent", OperationID: "getAgentContainers", Variant: "(terminals)",
			Consumes: []string{"version", "revision", "network.id", "network.name", "containers", "removals", "logs",
				"terminals[].id", "terminals[].kind", "terminals[].container", "terminals[].shell"},
			KeepsElements: []string{"terminals"},
			Exact:         []string{"version", "terminals[].kind"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				raw, _, err := client(base, op).Containers(ctx, "", 0)
				if err != nil {
					return err
				}
				l, err := control.ParseWanted(raw, laptop)
				if err != nil {
					return err
				}
				if len(l.Terminals) != 1 || l.Terminals[0].Kind != control.TerminalKindExec {
					return fmt.Errorf("terminals read as %+v", l.Terminals)
				}
				return nil
			},
		},
		{State: manager, OperationID: "putAgentServiceInspect", RequestHeaders: map[string]string{control.InspectHash: inspectHash}, Call: serviceInspect(inspectHash)},
	}
	terminalCall := func(ctx context.Context, base string, op contracts.Operation) error {
		res, err := client(base, op).OpenTerminal(ctx, op.Params["terminal"], func() io.Reader { return bytes.NewReader(nil) })
		if res != nil {
			_ = res.Body.Close()
		}
		return err
	}
	service := []string{"putAgentServiceInspect"}
	for _, r := range []struct {
		state      string
		status     int
		code       string
		operations []string
	}{
		{"containers of a node that was removed, asked by its agent", 401, control.AgentRefused, nil},
		{theirs + " whose clock is ten minutes slow", 401, control.ClockSkew, nil},
		{theirs + " with a token that was used", 401, control.TokenReplayed, nil},
		{"containers, asked too often by the agent of their node", 429, control.RateLimited, nil},
		{theirs + " with wrong values", 400, control.InvalidRequest, []string{"putAgentContainers", "putAgentContainerInspect", "putAgentContainerLogs", "putAgentServiceComparison", "putAgentServiceLogs"}},
		{theirs + ", while qits-observability does not answer", 503, "unavailable", []string{"putAgentContainerUsage"}},
		{"no such container, asked by the agent of a node", 404, "unknown-container", []string{"putAgentContainerInspect"}},
		{"no such container, asked by the agent of a node", 404, "unknown-question", []string{"putAgentContainerLogs", "putAgentServiceComparison", "putAgentServiceLogs"}},
		{"no such container, asked by the agent of a node", 404, "unknown-terminal", []string{"openAgentTerminal"}},
		{"services of a node that was removed, asked by its agent", 401, control.AgentRefused, service},
		{manager + " whose clock is ten minutes slow", 401, control.ClockSkew, service},
		{manager + " with a token that was used", 401, control.TokenReplayed, service},
		{"services, asked too often by the agent of their manager", 429, control.RateLimited, service},
		{manager + " with wrong values", 400, control.InvalidRequest, []string{"putAgentContainers", "putAgentServiceInspect"}},
		{"no such service, asked by the agent of a node", 404, "unknown-service", service},
	} {
		if r.operations == nil {
			r.operations = []string{"getAgentContainers", "putAgentContainers", "putAgentContainerInspect", "putAgentContainerUsage", "putAgentContainerLogs", "putAgentServiceComparison", "putAgentServiceLogs", "openAgentTerminal"}
		}
		for _, operation := range r.operations {
			row := refusal(r.state, r.status, r.code)
			row.OperationID, row.Variant = operation, "("+r.code+")"
			hash := inspectHash
			if r.status == http.StatusBadRequest {
				hash = "no hash"
			}
			if operation == "putAgentContainerInspect" || operation == "putAgentServiceInspect" {
				row.RequestHeaders = map[string]string{control.InspectHash: hash}
			}
			row.Call = func(ctx context.Context, base string, op contracts.Operation) error {
				var err error
				switch operation {
				case "getAgentContainers":
					_, _, err = client(base, op).Containers(ctx, "", 0)
				case "putAgentContainers":
					_, err = report(ctx, base, op)
				case "putAgentContainerInspect":
					err = inspect(hash)(ctx, base, op)
				case "putAgentContainerUsage":
					err = usage(ctx, base, op)
				case "putAgentServiceInspect":
					err = serviceInspect(hash)(ctx, base, op)
				case "putAgentServiceComparison":
					err = comparison(ctx, base, op)
				case "putAgentServiceLogs":
					err = serviceLogs(ctx, base, op)
				case "openAgentTerminal":
					err = terminalCall(ctx, base, op)
				default:
					err = logs(ctx, base, op)
				}
				return refused(err, r.status, r.code)
			}
			rows = append(rows, row)
		}
	}
	for i := range rows {
		rows[i].Trigger = trigger
		if rows[i].OperationID == "openAgentTerminal" {
			rows[i].Client = "internal/agent/control.Client.openTerminalOnce"
		} else {
			rows[i].Client = call
		}
	}
	return rows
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
