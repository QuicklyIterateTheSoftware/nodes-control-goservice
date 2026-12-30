package server

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

func (d Deps) ListShares(ctx context.Context, _ apigen.ListSharesCall) (none apigen.ListSharesAnswer, _ error) {
	shares, err := d.Nodes.Shares(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListShares200(shares), nil
}

func (d Deps) PutShare(ctx context.Context, call apigen.PutShareCall) (apigen.PutShareAnswer, error) {
	body, err := call.Body(maxBody)
	var share apigen.Share
	if err != nil {
		err = unreadable(err)
	} else {
		share, err = d.Nodes.PutShare(ctx, call.Node(), body, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutShareAnswer]{400: apigen.PutShare400, 404: apigen.PutShare404, 409: apigen.PutShare409})
	}
	return apigen.PutShare200(share), nil
}

func (d Deps) DeleteShare(ctx context.Context, call apigen.DeleteShareCall) (apigen.DeleteShareAnswer, error) {
	if err := d.Nodes.DeleteShare(ctx, call.Node(), by(ctx)); err != nil {
		return refused(err, problems[apigen.DeleteShareAnswer]{404: apigen.DeleteShare404, 409: apigen.DeleteShare409})
	}
	return apigen.DeleteShare204(), nil
}

func (d Deps) PutShareUse(ctx context.Context, call apigen.PutShareUseCall) (apigen.PutShareUseAnswer, error) {
	body, err := call.Body(maxBody)
	var share apigen.Share
	if err != nil {
		err = unreadable(err)
	} else {
		share, err = d.Nodes.UseShare(ctx, call.Node(), call.Other(), body, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutShareUseAnswer]{400: apigen.PutShareUse400, 404: apigen.PutShareUse404, 409: apigen.PutShareUse409})
	}
	return apigen.PutShareUse200(share), nil
}

func (d Deps) PutShareUploadLimit(ctx context.Context, call apigen.PutShareUploadLimitCall) (apigen.PutShareUploadLimitAnswer, error) {
	body, err := call.Body(maxBody)
	var share apigen.Share
	if err != nil {
		err = unreadable(err)
	} else {
		share, err = d.Nodes.LimitUploads(ctx, call.Node(), body, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutShareUploadLimitAnswer]{400: apigen.PutShareUploadLimit400, 404: apigen.PutShareUploadLimit404, 409: apigen.PutShareUploadLimit409})
	}
	return apigen.PutShareUploadLimit200(share), nil
}
