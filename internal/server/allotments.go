package server

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

func (d Deps) ListAllotments(ctx context.Context, call apigen.ListAllotmentsCall) (apigen.ListAllotmentsAnswer, error) {
	list, err := d.Nodes.Allotments(ctx, call.Node(), call.Service())
	if err != nil {
		return refused(err, problems[apigen.ListAllotmentsAnswer]{404: apigen.ListAllotments404})
	}
	return apigen.ListAllotments200(list), nil
}

func (d Deps) PutAllotment(ctx context.Context, call apigen.PutAllotmentCall) (apigen.PutAllotmentAnswer, error) {
	body, err := call.Body(maxBody)
	var row apigen.ServiceMemory
	switch {
	case err != nil:
		err = unreadable(err)
	case body.Percent == nil:
		err = nodes.Invalid("percent is missing")
	default:
		row, err = d.Nodes.PutAllotment(ctx, call.Node(), call.Service(), *body.Percent, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutAllotmentAnswer]{400: apigen.PutAllotment400, 404: apigen.PutAllotment404, 409: apigen.PutAllotment409})
	}
	return apigen.PutAllotment200(row), nil
}

func (d Deps) DeleteAllotment(ctx context.Context, call apigen.DeleteAllotmentCall) (apigen.DeleteAllotmentAnswer, error) {
	if err := d.Nodes.DeleteAllotment(ctx, call.Node(), call.Service(), by(ctx)); err != nil {
		return refused(err, problems[apigen.DeleteAllotmentAnswer]{404: apigen.DeleteAllotment404, 409: apigen.DeleteAllotment409})
	}
	return apigen.DeleteAllotment204(), nil
}

func (d Deps) PutAllotmentsState(ctx context.Context, call apigen.PutAllotmentsStateCall) (apigen.PutAllotmentsStateAnswer, error) {
	body, err := call.Body(maxBody)
	var node apigen.Node
	switch {
	case err != nil:
		err = unreadable(err)
	case body.State.IsZero():
		err = nodes.Invalid("state is missing: on or off")
	default:
		node, err = d.Nodes.PutAllotmentsApply(ctx, call.Node(), body.State == apigen.AllotmentsStateOn, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutAllotmentsStateAnswer]{400: apigen.PutAllotmentsState400, 404: apigen.PutAllotmentsState404, 409: apigen.PutAllotmentsState409})
	}
	return apigen.PutAllotmentsState200(node), nil
}
