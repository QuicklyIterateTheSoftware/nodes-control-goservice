package server

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

var backupReaders = []string{"qits:admin", "qits:admin-agent", "qits:desk-admin", "qits:agent"}

func (d Deps) GetBackup(ctx context.Context, _ apigen.GetBackupCall) (none apigen.GetBackupAnswer, _ error) {
	cfg, err := d.Nodes.Backup(ctx)
	if err != nil {
		return none, err
	}
	return apigen.GetBackup200(cfg), nil
}

func (d Deps) PutNodeBackupStore(ctx context.Context, call apigen.PutNodeBackupStoreCall) (apigen.PutNodeBackupStoreAnswer, error) {
	body, err := call.Body(maxBody)
	var node apigen.Node
	if err != nil {
		err = unreadable(err)
	} else {
		node, err = d.Nodes.PutBackupStore(ctx, call.Node(), body.Enabled, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutNodeBackupStoreAnswer]{
			400: apigen.PutNodeBackupStore400,
			404: apigen.PutNodeBackupStore404,
			409: apigen.PutNodeBackupStore409,
		})
	}
	return apigen.PutNodeBackupStore200(node), nil
}

func (d Deps) PutNodeRestoreTest(ctx context.Context, call apigen.PutNodeRestoreTestCall) (apigen.PutNodeRestoreTestAnswer, error) {
	body, err := call.Body(maxBody)
	var node apigen.Node
	if err != nil {
		err = unreadable(err)
	} else {
		node, err = d.Nodes.PutRestoreTest(ctx, call.Node(), body.Enabled, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutNodeRestoreTestAnswer]{
			400: apigen.PutNodeRestoreTest400,
			404: apigen.PutNodeRestoreTest404,
			409: apigen.PutNodeRestoreTest409,
		})
	}
	return apigen.PutNodeRestoreTest200(node), nil
}
