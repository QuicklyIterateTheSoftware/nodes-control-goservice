package server

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

const (
	maxService        = 512 << 10
	maxServiceInspect = 512 << 10
	maxComparison     = 1 << 20
)

func (d Deps) ListServices(ctx context.Context, call apigen.ListServicesCall) (apigen.ListServicesAnswer, error) {
	list, err := d.Nodes.Services(ctx, call.Swarm(), call.Consumer())
	if err != nil {
		return refused(err, problems[apigen.ListServicesAnswer]{404: apigen.ListServices404})
	}
	return apigen.ListServices200(list), nil
}

func (d Deps) GetService(ctx context.Context, call apigen.GetServiceCall) (apigen.GetServiceAnswer, error) {
	s, err := d.Nodes.Service(ctx, call.Service())
	if err != nil {
		return refused(err, problems[apigen.GetServiceAnswer]{404: apigen.GetService404})
	}
	return apigen.GetService200(s), nil
}

func (d Deps) PutService(ctx context.Context, call apigen.PutServiceCall) (apigen.PutServiceAnswer, error) {
	body, err := call.Body(maxService)
	var s apigen.Service
	created := false
	if err != nil {
		err = unreadableContainer(err)
	} else {
		s, created, err = d.Nodes.PutService(ctx, call.Service(), body, by(ctx), auth.ClaimsFrom(ctx).ServiceProject, service(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutServiceAnswer]{400: apigen.PutService400, 403: apigen.PutService403, 404: apigen.PutService404, 409: apigen.PutService409})
	}
	if created {
		return apigen.PutService201(s), nil
	}
	return apigen.PutService200(s), nil
}

func (d Deps) RemoveService(ctx context.Context, call apigen.RemoveServiceCall) (apigen.RemoveServiceAnswer, error) {
	s, err := d.Nodes.RemoveService(ctx, call.Service(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.RemoveServiceAnswer]{404: apigen.RemoveService404, 409: apigen.RemoveService409})
	}
	if s == nil {
		return apigen.RemoveService204(), nil
	}
	return apigen.RemoveService202(*s), nil
}

func (d Deps) HandBackService(ctx context.Context, call apigen.HandBackServiceCall) (apigen.HandBackServiceAnswer, error) {
	s, err := d.Nodes.HandBackService(ctx, call.Service(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.HandBackServiceAnswer]{404: apigen.HandBackService404, 409: apigen.HandBackService409})
	}
	if s == nil {
		return apigen.HandBackService204(), nil
	}
	return apigen.HandBackService202(*s), nil
}

func (d Deps) TakeOverService(ctx context.Context, call apigen.TakeOverServiceCall) (apigen.TakeOverServiceAnswer, error) {
	body, err := call.Body(maxBody)
	var s apigen.Service
	created := false
	if err != nil {
		err = unreadable(err)
	} else {
		s, created, err = d.Nodes.TakeOverService(ctx, call.Service(), body, by(ctx), service(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.TakeOverServiceAnswer]{400: apigen.TakeOverService400, 404: apigen.TakeOverService404, 409: apigen.TakeOverService409})
	}
	if created {
		return apigen.TakeOverService201(s), nil
	}
	return apigen.TakeOverService200(s), nil
}

func (d Deps) ListServiceResults(ctx context.Context, call apigen.ListServiceResultsCall) (apigen.ListServiceResultsAnswer, error) {
	list, err := d.Nodes.ServiceResults(ctx, call.Service(), call.Deployment())
	if err != nil {
		return refused(err, problems[apigen.ListServiceResultsAnswer]{404: apigen.ListServiceResults404})
	}
	return apigen.ListServiceResults200(list), nil
}

func (d Deps) GetServiceLogs(ctx context.Context, call apigen.GetServiceLogsCall) (apigen.GetServiceLogsAnswer, error) {
	limit, err := call.Limit()
	var logs apigen.ServiceLogs
	if err != nil {
		err = nodes.Invalid("limit is no number of lines")
	} else {
		logs, err = d.Nodes.ServiceLogs(ctx, call.Service(), call.Task(), limit)
	}
	if err != nil {
		return refused(err, problems[apigen.GetServiceLogsAnswer]{
			400: apigen.GetServiceLogs400, 404: apigen.GetServiceLogs404, 409: apigen.GetServiceLogs409,
			503: apigen.GetServiceLogs503, 504: apigen.GetServiceLogs504,
		})
	}
	return apigen.GetServiceLogs200(logs).With("Cache-Control", "no-store"), nil
}

func (d Deps) PutAgentServiceLogs(ctx context.Context, call apigen.PutAgentServiceLogsCall) (apigen.PutAgentServiceLogsAnswer, error) {
	agent, err := d.dockerAgent(ctx, call.NodesAgentToken())
	if err == nil {
		var body apigen.ReportedServiceLogs
		if body, err = call.Body(maxLogs); err != nil {
			err = unreadableContainer(err)
		} else {
			err = d.Nodes.AnswerServiceLogs(ctx, agent, call.Question(), body)
		}
	}
	if err != nil {
		return refused(err, problems[apigen.PutAgentServiceLogsAnswer]{400: apigen.PutAgentServiceLogs400,
			401: withTime(d, apigen.PutAgentServiceLogs401), 404: apigen.PutAgentServiceLogs404, 429: later(apigen.PutAgentServiceLogs429)})
	}
	return apigen.PutAgentServiceLogs204(), nil
}

func (d Deps) RestartService(ctx context.Context, call apigen.RestartServiceCall) (apigen.RestartServiceAnswer, error) {
	body, err := call.Body(maxBody)
	var s apigen.Service
	if err != nil {
		err = unreadable(err)
	} else {
		deployment := ""
		if body != nil {
			deployment = body.Deployment
		}
		s, err = d.Nodes.RestartService(ctx, call.Service(), deployment, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.RestartServiceAnswer]{400: apigen.RestartService400, 404: apigen.RestartService404, 409: apigen.RestartService409})
	}
	return apigen.RestartService200(s), nil
}

func (d Deps) PutServiceReplicas(ctx context.Context, call apigen.PutServiceReplicasCall) (apigen.PutServiceReplicasAnswer, error) {
	body, err := call.Body(maxBody)
	var s apigen.Service
	if err != nil {
		err = unreadable(err)
	} else {
		s, err = d.Nodes.PutServiceReplicas(ctx, call.Service(), body.Replicas, body.Deployment, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutServiceReplicasAnswer]{
			400: apigen.PutServiceReplicas400, 404: apigen.PutServiceReplicas404, 409: apigen.PutServiceReplicas409})
	}
	return apigen.PutServiceReplicas200(s), nil
}

func (d Deps) ListSwarms(ctx context.Context, _ apigen.ListSwarmsCall) (none apigen.ListSwarmsAnswer, _ error) {
	list, err := d.Nodes.Swarms(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListSwarms200(list), nil
}

func (d Deps) ListSwarmVolumeNodes(ctx context.Context, call apigen.ListSwarmVolumeNodesCall) (apigen.ListSwarmVolumeNodesAnswer, error) {
	list, err := d.Nodes.SwarmVolumeNodes(ctx, call.Swarm(), call.Name())
	if err != nil {
		return refused(err, problems[apigen.ListSwarmVolumeNodesAnswer]{400: apigen.ListSwarmVolumeNodes400, 404: apigen.ListSwarmVolumeNodes404})
	}
	return apigen.ListSwarmVolumeNodes200(list), nil
}

func (d Deps) PutAgentServiceInspect(ctx context.Context, call apigen.PutAgentServiceInspectCall) (apigen.PutAgentServiceInspectAnswer, error) {
	agent, err := d.dockerAgent(ctx, call.NodesAgentToken())
	if err == nil {
		var body apigen.ServiceInspect
		if body, err = call.Body(maxServiceInspect); err != nil {
			err = unreadableContainer(err)
		} else {
			err = d.Nodes.PutServiceInspect(ctx, agent, call.Service(), call.InspectHash(), body)
		}
	}
	if err != nil {
		return refused(err, problems[apigen.PutAgentServiceInspectAnswer]{400: apigen.PutAgentServiceInspect400,
			401: withTime(d, apigen.PutAgentServiceInspect401), 404: apigen.PutAgentServiceInspect404, 429: later(apigen.PutAgentServiceInspect429)})
	}
	return apigen.PutAgentServiceInspect204(), nil
}

func (d Deps) CompareService(ctx context.Context, call apigen.CompareServiceCall) (apigen.CompareServiceAnswer, error) {
	body, err := call.Body(maxService)
	var c apigen.ServiceComparison
	if err != nil {
		err = unreadableContainer(err)
	} else {
		c, err = d.Nodes.CompareService(ctx, body, call.Replaces(), auth.ClaimsFrom(ctx).ServiceProject, service(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.CompareServiceAnswer]{400: apigen.CompareService400, 403: apigen.CompareService403, 404: apigen.CompareService404, 409: apigen.CompareService409,
			503: apigen.CompareService503, 504: apigen.CompareService504})
	}
	return apigen.CompareService200(c), nil
}

func (d Deps) RollBackService(ctx context.Context, call apigen.RollBackServiceCall) (apigen.RollBackServiceAnswer, error) {
	body, err := call.Body(maxBody)
	var s apigen.Service
	if err != nil {
		err = unreadable(err)
	} else {
		deployment := ""
		if body != nil {
			deployment = body.Deployment
		}
		s, err = d.Nodes.RollBackService(ctx, call.Service(), deployment, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.RollBackServiceAnswer]{400: apigen.RollBackService400, 404: apigen.RollBackService404, 409: apigen.RollBackService409})
	}
	return apigen.RollBackService200(s), nil
}

func (d Deps) PutAgentServiceComparison(ctx context.Context, call apigen.PutAgentServiceComparisonCall) (apigen.PutAgentServiceComparisonAnswer, error) {
	agent, err := d.dockerAgent(ctx, call.NodesAgentToken())
	if err == nil {
		var body apigen.ReportedComparison
		if body, err = call.Body(maxComparison); err != nil {
			err = unreadableContainer(err)
		} else {
			err = d.Nodes.AnswerComparison(ctx, agent, call.Question(), body)
		}
	}
	if err != nil {
		return refused(err, problems[apigen.PutAgentServiceComparisonAnswer]{400: apigen.PutAgentServiceComparison400,
			401: withTime(d, apigen.PutAgentServiceComparison401), 404: apigen.PutAgentServiceComparison404, 429: later(apigen.PutAgentServiceComparison429)})
	}
	return apigen.PutAgentServiceComparison204(), nil
}
