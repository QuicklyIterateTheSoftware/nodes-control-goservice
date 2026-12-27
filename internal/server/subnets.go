package server

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

func (d Deps) ListSubnets(ctx context.Context, _ apigen.ListSubnetsCall) (none apigen.ListSubnetsAnswer, _ error) {
	overview, err := d.Nodes.Subnets(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListSubnets200(overview), nil
}

func (d Deps) PutSwarmSubnet(ctx context.Context, call apigen.PutSwarmSubnetCall) (apigen.PutSwarmSubnetAnswer, error) {
	body, err := call.Body(maxBody)
	var node apigen.NodeSubnets
	if err != nil {
		err = unreadable(err)
	} else {
		node, err = d.Nodes.PutSwarmSubnet(ctx, call.Node(), body.Subnet, body.NetworkSize, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutSwarmSubnetAnswer]{
			400: apigen.PutSwarmSubnet400, 404: apigen.PutSwarmSubnet404, 409: apigen.PutSwarmSubnet409})
	}
	return apigen.PutSwarmSubnet200(node), nil
}

func (d Deps) CreateNodeSwarm(ctx context.Context, call apigen.CreateNodeSwarmCall) (apigen.CreateNodeSwarmAnswer, error) {
	node, err := d.Nodes.SwitchToSwarm(ctx, call.Node(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.CreateNodeSwarmAnswer]{
			404: apigen.CreateNodeSwarm404, 409: apigen.CreateNodeSwarm409, 503: apigen.CreateNodeSwarm503})
	}
	return apigen.CreateNodeSwarm202(node), nil
}
