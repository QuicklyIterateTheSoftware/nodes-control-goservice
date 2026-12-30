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

func (d Deps) ListCleanupRuns(ctx context.Context, call apigen.ListCleanupRunsCall) (apigen.ListCleanupRunsAnswer, error) {
	runs, err := d.Nodes.CleanupRuns(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.ListCleanupRunsAnswer]{404: apigen.ListCleanupRuns404})
	}
	return apigen.ListCleanupRuns200(runs), nil
}

func (d Deps) RunCleanup(ctx context.Context, call apigen.RunCleanupCall) (apigen.RunCleanupAnswer, error) {
	body, err := call.Body(maxBody)
	var run apigen.CleanupRunDetails
	if err != nil {
		err = unreadable(err)
	} else {
		if body == nil {
			body = &apigen.CleanupRunRequest{} // a dry run
		}
		run, err = d.Nodes.RunCleanup(ctx, call.Node(), *body, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.RunCleanupAnswer]{400: apigen.RunCleanup400, 404: apigen.RunCleanup404, 409: apigen.RunCleanup409, 503: apigen.RunCleanup503})
	}
	return apigen.RunCleanup200(run), nil
}
