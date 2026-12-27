package server

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

func (d Deps) ListCleanups(ctx context.Context, _ apigen.ListCleanupsCall) (none apigen.ListCleanupsAnswer, _ error) {
	overview, err := d.Nodes.Cleanups(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListCleanups200(overview), nil
}

func (d Deps) GetNodeCleanup(ctx context.Context, call apigen.GetNodeCleanupCall) (apigen.GetNodeCleanupAnswer, error) {
	node, err := d.Nodes.Cleanup(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.GetNodeCleanupAnswer]{404: apigen.GetNodeCleanup404})
	}
	return apigen.GetNodeCleanup200(node), nil
}
