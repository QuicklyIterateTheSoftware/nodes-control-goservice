package server

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

func (d Deps) ListMirrors(ctx context.Context, _ apigen.ListMirrorsCall) (none apigen.ListMirrorsAnswer, _ error) {
	mirrors, err := d.Nodes.Mirrors(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListMirrors200(mirrors), nil
}

func (d Deps) GetNodeMirror(ctx context.Context, call apigen.GetNodeMirrorCall) (apigen.GetNodeMirrorAnswer, error) {
	mirror, err := d.Nodes.Mirror(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.GetNodeMirrorAnswer]{404: apigen.GetNodeMirror404})
	}
	return apigen.GetNodeMirror200(mirror), nil
}

func (d Deps) PutNodeMirror(ctx context.Context, call apigen.PutNodeMirrorCall) (apigen.PutNodeMirrorAnswer, error) {
	body, err := call.Body(maxBody)
	var mirror apigen.NodeMirror
	if err != nil {
		err = unreadable(err)
	} else {
		mirror, err = d.Nodes.SwitchMirror(ctx, call.Node(), body, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutNodeMirrorAnswer]{400: apigen.PutNodeMirror400, 404: apigen.PutNodeMirror404, 409: apigen.PutNodeMirror409})
	}
	return apigen.PutNodeMirror200(mirror), nil
}

func (d Deps) ResetNodeMirror(ctx context.Context, call apigen.ResetNodeMirrorCall) (apigen.ResetNodeMirrorAnswer, error) {
	body, err := call.Body(maxBody)
	var mirror apigen.NodeMirror
	if err != nil {
		err = unreadable(err)
	} else {
		mirror, err = d.Nodes.ResetMirror(ctx, call.Node(), body.Part, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.ResetNodeMirrorAnswer]{400: apigen.ResetNodeMirror400, 404: apigen.ResetNodeMirror404, 409: apigen.ResetNodeMirror409})
	}
	return apigen.ResetNodeMirror200(mirror), nil
}

func (d Deps) DeleteMirrorReset(ctx context.Context, call apigen.DeleteMirrorResetCall) (apigen.DeleteMirrorResetAnswer, error) {
	part, err := call.Part()
	var mirror apigen.NodeMirror
	if err != nil {
		err = unreadable(err)
	} else {
		mirror, err = d.Nodes.TakeBackMirrorReset(ctx, call.Node(), part, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.DeleteMirrorResetAnswer]{400: apigen.DeleteMirrorReset400, 404: apigen.DeleteMirrorReset404, 409: apigen.DeleteMirrorReset409})
	}
	return apigen.DeleteMirrorReset200(mirror), nil
}

func (d Deps) ListImagePins(ctx context.Context, _ apigen.ListImagePinsCall) (none apigen.ListImagePinsAnswer, _ error) {
	pins, err := d.Nodes.ImagePins(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListImagePins200(pins), nil
}
