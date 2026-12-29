package server

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

func (d Deps) ListNodeImages(ctx context.Context, call apigen.ListNodeImagesCall) (apigen.ListNodeImagesAnswer, error) {
	list, err := d.Nodes.NodeImages(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.ListNodeImagesAnswer]{404: apigen.ListNodeImages404})
	}
	return apigen.ListNodeImages200(list), nil
}

func (d Deps) ListNodeVolumes(ctx context.Context, call apigen.ListNodeVolumesCall) (apigen.ListNodeVolumesAnswer, error) {
	list, err := d.Nodes.NodeVolumes(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.ListNodeVolumesAnswer]{404: apigen.ListNodeVolumes404})
	}
	return apigen.ListNodeVolumes200(list), nil
}

func (d Deps) ListNodeConfigs(ctx context.Context, call apigen.ListNodeConfigsCall) (apigen.ListNodeConfigsAnswer, error) {
	list, err := d.Nodes.NodeConfigs(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.ListNodeConfigsAnswer]{404: apigen.ListNodeConfigs404})
	}
	return apigen.ListNodeConfigs200(list), nil
}

func (d Deps) ListNodeSecrets(ctx context.Context, call apigen.ListNodeSecretsCall) (apigen.ListNodeSecretsAnswer, error) {
	list, err := d.Nodes.NodeSecrets(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.ListNodeSecretsAnswer]{404: apigen.ListNodeSecrets404})
	}
	return apigen.ListNodeSecrets200(list), nil
}
