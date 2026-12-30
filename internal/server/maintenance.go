package server

import (
	"context"
	"encoding/json"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

func (d Deps) GetNodeMaintenance(ctx context.Context, call apigen.GetNodeMaintenanceCall) (apigen.GetNodeMaintenanceAnswer, error) {
	found, err := d.Nodes.Maintenance(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.GetNodeMaintenanceAnswer]{404: apigen.GetNodeMaintenance404})
	}
	return apigen.GetNodeMaintenance200(found), nil
}

func (d Deps) PutNodeMaintenance(ctx context.Context, call apigen.PutNodeMaintenanceCall) (apigen.PutNodeMaintenanceAnswer, error) {
	body, err := call.Body(maxBody)
	var now apigen.NodeMaintenance
	if err != nil {
		err = unreadable(err)
	} else {
		now, err = d.Nodes.PutMaintenance(ctx, call.Node(), nodes.WindowRequest{StartsAt: body.StartsAt, Until: body.Until, Reason: body.Reason,
			Stop: body.Containers == apigen.MaintenanceContainersStop}, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutNodeMaintenanceAnswer]{400: apigen.PutNodeMaintenance400, 404: apigen.PutNodeMaintenance404, 409: apigen.PutNodeMaintenance409})
	}
	return apigen.PutNodeMaintenance200(now), nil
}

func (d Deps) EndNodeMaintenance(ctx context.Context, call apigen.EndNodeMaintenanceCall) (apigen.EndNodeMaintenanceAnswer, error) {
	now, err := d.Nodes.EndMaintenance(ctx, call.Node(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.EndNodeMaintenanceAnswer]{404: apigen.EndNodeMaintenance404, 409: apigen.EndNodeMaintenance409})
	}
	return apigen.EndNodeMaintenance200(now), nil
}

func (d Deps) ListMaintenanceSchedules(ctx context.Context, call apigen.ListMaintenanceSchedulesCall) (apigen.ListMaintenanceSchedulesAnswer, error) {
	found, err := d.Nodes.Maintenance(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.ListMaintenanceSchedulesAnswer]{404: apigen.ListMaintenanceSchedules404})
	}
	return apigen.ListMaintenanceSchedules200(found.Schedules), nil
}

func (d Deps) AddMaintenanceSchedule(ctx context.Context, call apigen.AddMaintenanceScheduleCall) (apigen.AddMaintenanceScheduleAnswer, error) {
	body, err := call.Body(maxBody)
	var days []string
	var added apigen.MaintenanceSchedule
	if err != nil {
		err = unreadable(err)
	} else if len(body.Days) > 0 && json.Unmarshal(body.Days, &days) != nil {
		err = nodes.Invalid("days is a list of days of the week, MON to SUN")
	} else {
		added, err = d.Nodes.AddMaintenanceSchedule(ctx, call.Node(), nodes.ScheduleRequest{Days: days, Start: body.Start, End: body.End, Zone: body.Zone, Reason: body.Reason,
			Stop: body.Containers == apigen.MaintenanceContainersStop}, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.AddMaintenanceScheduleAnswer]{400: apigen.AddMaintenanceSchedule400, 404: apigen.AddMaintenanceSchedule404, 409: apigen.AddMaintenanceSchedule409})
	}
	return apigen.AddMaintenanceSchedule201(added), nil
}

func (d Deps) EndMaintenanceOccurrence(ctx context.Context, call apigen.EndMaintenanceOccurrenceCall) (apigen.EndMaintenanceOccurrenceAnswer, error) {
	now, err := d.Nodes.EndMaintenanceOccurrence(ctx, call.Node(), call.Schedule(), call.StartedAt(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.EndMaintenanceOccurrenceAnswer]{400: apigen.EndMaintenanceOccurrence400, 404: apigen.EndMaintenanceOccurrence404, 409: apigen.EndMaintenanceOccurrence409})
	}
	return apigen.EndMaintenanceOccurrence200(now), nil
}

func (d Deps) RemoveMaintenanceSchedule(ctx context.Context, call apigen.RemoveMaintenanceScheduleCall) (apigen.RemoveMaintenanceScheduleAnswer, error) {
	if err := d.Nodes.RemoveMaintenanceSchedule(ctx, call.Node(), call.Schedule(), by(ctx)); err != nil {
		return refused(err, problems[apigen.RemoveMaintenanceScheduleAnswer]{404: apigen.RemoveMaintenanceSchedule404, 409: apigen.RemoveMaintenanceSchedule409})
	}
	return apigen.RemoveMaintenanceSchedule204(), nil
}
