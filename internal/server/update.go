package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// runnerRole is that of the runners of qits-system, one on each target.
const runnerRole = "qits:target-runner"

var buildForm = regexp.MustCompile(`^[0-9a-f]{64}$`)

// AskAgentUpdate answers the runner of a node, about that node only.
func (d Deps) AskAgentUpdate(ctx context.Context, call apigen.AskAgentUpdateCall) (none apigen.AskAgentUpdateAnswer, _ error) {
	refuse := func(err error) (apigen.AskAgentUpdateAnswer, error) {
		return refused(err, problems[apigen.AskAgentUpdateAnswer]{400: apigen.AskAgentUpdate400, 404: apigen.AskAgentUpdate404, 503: apigen.AskAgentUpdate503})
	}
	body, err := call.Body(maxBody)
	switch {
	case err != nil:
		return refuse(unreadable(err))
	case body.Platform.IsZero():
		return refuse(nodes.Invalid("platform is missing: linux-amd64 or linux-arm64"))
	case !buildForm.MatchString(body.Installed):
		return refuse(nodes.Invalid("installed is not 64 hexadecimal digits"))
	case !runs(auth.ClaimsFrom(ctx), call.Node()):
		return refuse(nodes.ErrUnknownNode)
	}
	newest := d.newest()
	if newest == nil {
		return refuse(&nodes.Refusal{Code: noProgram.Code, Message: "no release of the agent has been read yet, or it names no build"})
	}
	out, err := d.Nodes.AgentUpdate(ctx, call.Node(), nodes.UpdateAsk{Installed: body.Installed, PlatformHost: body.PlatformHost, Failed: body.Failed}, *newest)
	if err != nil {
		return refuse(err)
	}
	if out.State == apigen.AgentUpdateStateInstall {
		p, _ := d.program(body.Platform.String())
		if p.Version != newest.Version { // a release came in between: the next question gets it
			return refuse(&nodes.Refusal{Code: noProgram.Code, Message: "a new release is being read"})
		}
		out.Sha256 = &p.SHA256
	}
	return apigen.AskAgentUpdate200(out), nil
}

// AskOwnAgentUpdate answers the updater of an agent, which signs as the node. Agents that were off for months ask it, so it is only ever added to
// (oldestupdater_test.go).
func (d Deps) AskOwnAgentUpdate(ctx context.Context, call apigen.AskOwnAgentUpdateCall) (apigen.AskOwnAgentUpdateAnswer, error) {
	refuse := func(err error) (apigen.AskOwnAgentUpdateAnswer, error) {
		return refused(err, problems[apigen.AskOwnAgentUpdateAnswer]{400: apigen.AskOwnAgentUpdate400, 401: withTime(d, apigen.AskOwnAgentUpdate401), 429: later(apigen.AskOwnAgentUpdate429)})
	}
	agent, err := d.agent(ctx, call.NodesAgentToken())
	if err != nil {
		return refuse(err)
	}
	body, err := call.Body(maxBody)
	switch {
	case err != nil:
		return refuse(unreadable(err))
	case body.Platform.IsZero():
		return refuse(nodes.Invalid("platform is missing: linux-amd64 or linux-arm64"))
	case !buildForm.MatchString(body.Installed):
		return refuse(nodes.Invalid("installed is not 64 hexadecimal digits"))
	}
	newest := d.newest()
	out, err := d.Nodes.OwnAgentUpdate(ctx, agent, nodes.UpdateAsk{Installed: body.Installed, Proven: body.Proven, Failed: body.Failed, Waiting: body.Waiting}, newest)
	if err != nil {
		return refuse(err)
	}
	if out.State == apigen.AgentUpdateStateInstall {
		p, _ := d.program(body.Platform.String())
		if p.Version != newest.Version { // a release came in between: the next question gets it
			reason := "a new release is being read"
			out = apigen.AgentUpdate{State: apigen.AgentUpdateStateWait, Reason: &reason, Version: nil, Build: nil, Sha256: nil, OfferedAt: nil, ExpectReport: false, Confirmed: false}
		} else {
			out.Sha256 = &p.SHA256
		}
	}
	return apigen.AskOwnAgentUpdate200(out), nil
}

// newest is the release of the agent that this service offers, nil without one that names its build.
func (d Deps) newest() *nodes.Release {
	amd64, ok1 := d.program("linux-amd64")
	arm64, ok2 := d.program("linux-arm64")
	if !ok1 || !ok2 || amd64.Version != arm64.Version || amd64.Build == "" || amd64.Build != arm64.Build {
		return nil
	}
	return &nodes.Release{Version: amd64.Version, Build: amd64.Build}
}

func (d Deps) GetAgentRollout(ctx context.Context, _ apigen.GetAgentRolloutCall) (none apigen.GetAgentRolloutAnswer, _ error) {
	out, err := d.Nodes.AgentRollout(ctx, d.newest())
	if err != nil {
		return none, err
	}
	return apigen.GetAgentRollout200(out), nil
}

func (d Deps) RetryAgentRollout(ctx context.Context, call apigen.RetryAgentRolloutCall) (apigen.RetryAgentRolloutAnswer, error) {
	refuse := func(err error) (apigen.RetryAgentRolloutAnswer, error) {
		return refused(err, problems[apigen.RetryAgentRolloutAnswer]{400: apigen.RetryAgentRollout400, 409: apigen.RetryAgentRollout409})
	}
	body, err := call.Body(maxBody)
	if err != nil {
		return refuse(unreadable(err))
	}
	skip := body != nil && body.Skip != nil && *body.Skip
	out, err := d.Nodes.RetryAgentRollout(ctx, d.newest(), skip, by(ctx))
	if err != nil {
		return refuse(err)
	}
	return apigen.RetryAgentRollout200(out), nil
}

// runs reports whether the caller is the runner of the target: its own client, and nobody on its behalf.
func runs(claims *auth.Claims, target string) bool {
	if claims == nil || claims.ContextKind != "target-runner" || len(claims.Act) != 0 {
		return false
	}
	id := claimOf(claims, "context_id")
	return id != "" && strings.EqualFold(id, target)
}

// claimOf is a text in a token that auth.Claims does not have, "" for none.
func claimOf(claims *auth.Claims, name string) string {
	parts := strings.Split(claims.Raw, ".") // checked by the gate already
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	var all map[string]any
	if err != nil || json.Unmarshal(raw, &all) != nil {
		return ""
	}
	text, _ := all[name].(string)
	return text
}
