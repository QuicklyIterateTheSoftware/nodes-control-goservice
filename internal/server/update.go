package server

import (
	"context"
	"regexp"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

var buildForm = regexp.MustCompile(`^[0-9a-f]{64}$`)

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
