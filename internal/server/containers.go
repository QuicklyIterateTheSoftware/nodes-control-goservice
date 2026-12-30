package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

const (
	maxContainer       = 128 << 10
	maxContainerReport = 16 << 20 // the ends of three logs are up to 18 KiB for each service, until its result is taken over
	maxInspect         = 256 << 10
	maxLogs            = 1 << 20
)

// unreadableContainer is unreadable for a body that has secrets: it shows no value at all, as somebody may have put one in the
// wrong place.
func unreadableContainer(err error) error {
	var enum *apicall.EnumError
	if tooLarge := new(http.MaxBytesError); errors.As(err, &tooLarge) {
		return nodes.Invalid("the body is larger than %d bytes", tooLarge.Limit)
	} else if errors.As(err, &enum) {
		return nodes.Invalid("a value of the body is no %s", enum.Enum)
	}
	return nodes.Invalid("the body is not the JSON this operation takes")
}

func (d Deps) ListContainers(ctx context.Context, call apigen.ListContainersCall) (apigen.ListContainersAnswer, error) {
	list, err := d.Nodes.Containers(ctx, call.Node(), call.Consumer())
	if err != nil {
		return refused(err, problems[apigen.ListContainersAnswer]{404: apigen.ListContainers404})
	}
	return apigen.ListContainers200(list), nil
}

func (d Deps) GetContainer(ctx context.Context, call apigen.GetContainerCall) (apigen.GetContainerAnswer, error) {
	c, err := d.Nodes.Container(ctx, call.Container())
	if err != nil {
		return refused(err, problems[apigen.GetContainerAnswer]{404: apigen.GetContainer404})
	}
	return apigen.GetContainer200(c), nil
}

func (d Deps) PutContainer(ctx context.Context, call apigen.PutContainerCall) (apigen.PutContainerAnswer, error) {
	body, err := call.Body(maxContainer)
	var c apigen.Container
	created := false
	if err != nil {
		err = unreadableContainer(err)
	} else {
		c, created, err = d.Nodes.PutContainer(ctx, call.Container(), body, auth.ClaimsFrom(ctx).ServiceProject, service(ctx), by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutContainerAnswer]{
			400: apigen.PutContainer400, 403: apigen.PutContainer403, 404: apigen.PutContainer404, 409: apigen.PutContainer409})
	}
	if created {
		return apigen.PutContainer201(c), nil
	}
	return apigen.PutContainer200(c), nil
}

func (d Deps) GiveUpContainer(ctx context.Context, call apigen.GiveUpContainerCall) (apigen.GiveUpContainerAnswer, error) {
	c, err := d.Nodes.GiveUpContainer(ctx, call.Container(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.GiveUpContainerAnswer]{404: apigen.GiveUpContainer404})
	}
	if c == nil {
		return apigen.GiveUpContainer204(), nil
	}
	return apigen.GiveUpContainer202(*c), nil
}

func (d Deps) StartContainer(ctx context.Context, call apigen.StartContainerCall) (apigen.StartContainerAnswer, error) {
	c, err := d.Nodes.StartContainer(ctx, call.Container(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.StartContainerAnswer]{404: apigen.StartContainer404, 409: apigen.StartContainer409})
	}
	return apigen.StartContainer200(c), nil
}

func (d Deps) StopContainer(ctx context.Context, call apigen.StopContainerCall) (apigen.StopContainerAnswer, error) {
	c, err := d.Nodes.StopContainer(ctx, call.Container(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.StopContainerAnswer]{404: apigen.StopContainer404, 409: apigen.StopContainer409})
	}
	return apigen.StopContainer200(c), nil
}

func (d Deps) PutContainerMemory(ctx context.Context, call apigen.PutContainerMemoryCall) (apigen.PutContainerMemoryAnswer, error) {
	body, err := call.Body(maxBody)
	var c apigen.Container
	if err != nil {
		err = unreadable(err)
	} else {
		c, err = d.Nodes.PutContainerMemory(ctx, call.Container(), body.MemoryMb, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutContainerMemoryAnswer]{
			400: apigen.PutContainerMemory400, 404: apigen.PutContainerMemory404, 409: apigen.PutContainerMemory409})
	}
	return apigen.PutContainerMemory200(c), nil
}

func (d Deps) RemoveContainerVolume(ctx context.Context, call apigen.RemoveContainerVolumeCall) (apigen.RemoveContainerVolumeAnswer, error) {
	c, err := d.Nodes.RemoveContainerVolume(ctx, call.Container(), call.Volume(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.RemoveContainerVolumeAnswer]{404: apigen.RemoveContainerVolume404, 409: apigen.RemoveContainerVolume409})
	}
	return apigen.RemoveContainerVolume202(c), nil
}

func (d Deps) GetContainerLogs(ctx context.Context, call apigen.GetContainerLogsCall) (apigen.GetContainerLogsAnswer, error) {
	limit, err := call.Limit()
	var page apigen.ContainerLogs
	if err != nil {
		err = nodes.Invalid("limit is no number of lines")
	} else {
		page, err = d.Nodes.Logs(ctx, call.Container(), call.Cursor(), limit)
	}
	if err != nil {
		return refused(err, problems[apigen.GetContainerLogsAnswer]{400: apigen.GetContainerLogs400, 404: apigen.GetContainerLogs404,
			409: apigen.GetContainerLogs409, 503: apigen.GetContainerLogs503, 504: apigen.GetContainerLogs504})
	}
	return apigen.GetContainerLogs200(page).With("Cache-Control", "no-store"), nil
}

func (d Deps) GetContainerUsage(ctx context.Context, call apigen.GetContainerUsageCall) (apigen.GetContainerUsageAnswer, error) {
	from, err := call.From()
	var to *time.Time
	if err != nil {
		err = nodes.Invalid("from must be an RFC3339 timestamp")
	} else if to, err = call.To(); err != nil {
		err = nodes.Invalid("to must be an RFC3339 timestamp")
	}
	var series apigen.ContainerUsageSeries
	if err == nil {
		claims := auth.ClaimsFrom(ctx)
		only := claims.Subject
		if !claims.PlainServiceClient() {
			for _, role := range readers {
				if claims.HasRole(role) {
					only = ""
					break
				}
			}
		}
		series, err = d.Nodes.ContainerUsage(ctx, call.Container(), only, from, to)
	}
	if err != nil {
		return refused(err, problems[apigen.GetContainerUsageAnswer]{
			400: apigen.GetContainerUsage400,
			403: apigen.GetContainerUsage403,
			404: apigen.GetContainerUsage404,
		})
	}
	return apigen.GetContainerUsage200(series).With("Cache-Control", "no-store"), nil
}

func (d Deps) ListOrphans(ctx context.Context, _ apigen.ListOrphansCall) (none apigen.ListOrphansAnswer, _ error) {
	list, err := d.Nodes.Orphans(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListOrphans200(list), nil
}

func (d Deps) RemoveOrphan(ctx context.Context, call apigen.RemoveOrphanCall) (apigen.RemoveOrphanAnswer, error) {
	kind, err := call.Kind()
	var orphan apigen.Orphan
	if err != nil {
		err = nodes.Invalid("the kind of an orphan is container, volume or service")
	} else {
		orphan, err = d.Nodes.RemoveOrphan(ctx, call.Node(), kind, call.ID(), by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.RemoveOrphanAnswer]{400: apigen.RemoveOrphan400, 404: apigen.RemoveOrphan404})
	}
	return apigen.RemoveOrphan202(orphan), nil
}

func (d Deps) GetAgentContainers(ctx context.Context, call apigen.GetAgentContainersCall) (apigen.GetAgentContainersAnswer, error) {
	agent, err := d.dockerAgent(ctx, call.NodesAgentToken())
	var wait time.Duration
	if err == nil {
		wait, err = waitOf(call.Prefer(), call.IfNoneMatch())
	}
	var found *nodes.TaggedWanted
	if err == nil {
		found, err = d.Nodes.Wanted(ctx, agent, call.IfNoneMatch(), wait)
	}
	if err != nil {
		return refused(err, problems[apigen.GetAgentContainersAnswer]{400: apigen.GetAgentContainers400,
			401: withTime(d, apigen.GetAgentContainers401), 429: later(apigen.GetAgentContainers429)})
	}
	if found == nil {
		return apigen.GetAgentContainers304().With("ETag", call.IfNoneMatch()), nil
	}
	return apigen.GetAgentContainers200(found.List).With("ETag", found.Tag).With("Cache-Control", "no-store"), nil
}

func (d Deps) PutAgentContainers(ctx context.Context, call apigen.PutAgentContainersCall) (apigen.PutAgentContainersAnswer, error) {
	agent, err := d.dockerAgent(ctx, call.NodesAgentToken())
	var missing apigen.AgentContainerReportAnswer
	if err == nil {
		var body apigen.AgentContainerReport
		if body, err = call.Body(maxContainerReport); err != nil {
			err = unreadable(err)
		} else {
			missing, err = d.Nodes.ReportContainers(ctx, agent, body)
		}
	}
	if err != nil {
		return refused(err, problems[apigen.PutAgentContainersAnswer]{400: apigen.PutAgentContainers400,
			401: withTime(d, apigen.PutAgentContainers401), 429: later(apigen.PutAgentContainers429)})
	}
	return apigen.PutAgentContainers200(missing), nil
}

func (d Deps) PutAgentContainerUsage(ctx context.Context, call apigen.PutAgentContainerUsageCall) (apigen.PutAgentContainerUsageAnswer, error) {
	agent, err := d.dockerAgent(ctx, call.NodesAgentToken())
	if err == nil {
		var body apigen.AgentContainersUsage
		if body, err = call.Body(maxContainerReport); err != nil {
			err = unreadable(err)
		} else {
			err = d.Nodes.ReportUsage(ctx, agent, body)
		}
	}
	if err != nil {
		return refused(err, problems[apigen.PutAgentContainerUsageAnswer]{400: apigen.PutAgentContainerUsage400, 401: withTime(d, apigen.PutAgentContainerUsage401),
			429: later(apigen.PutAgentContainerUsage429), 503: apigen.PutAgentContainerUsage503})
	}
	return apigen.PutAgentContainerUsage204(), nil
}

func (d Deps) PutAgentContainerInspect(ctx context.Context, call apigen.PutAgentContainerInspectCall) (apigen.PutAgentContainerInspectAnswer, error) {
	agent, err := d.dockerAgent(ctx, call.NodesAgentToken())
	if err == nil {
		var body apigen.ContainerInspect
		if body, err = call.Body(maxInspect); err != nil {
			err = unreadableContainer(err)
		} else {
			err = d.Nodes.PutInspect(ctx, agent, call.Container(), call.InspectHash(), body)
		}
	}
	if err != nil {
		return refused(err, problems[apigen.PutAgentContainerInspectAnswer]{400: apigen.PutAgentContainerInspect400,
			401: withTime(d, apigen.PutAgentContainerInspect401), 404: apigen.PutAgentContainerInspect404, 429: later(apigen.PutAgentContainerInspect429)})
	}
	return apigen.PutAgentContainerInspect204(), nil
}

func (d Deps) PutAgentContainerLogs(ctx context.Context, call apigen.PutAgentContainerLogsCall) (apigen.PutAgentContainerLogsAnswer, error) {
	agent, err := d.dockerAgent(ctx, call.NodesAgentToken())
	if err == nil {
		var body apigen.ContainerLogs
		if body, err = call.Body(maxLogs); err != nil {
			err = unreadableContainer(err)
		} else {
			err = d.Nodes.AnswerLogs(ctx, agent, call.Question(), body)
		}
	}
	if err != nil {
		return refused(err, problems[apigen.PutAgentContainerLogsAnswer]{400: apigen.PutAgentContainerLogs400,
			401: withTime(d, apigen.PutAgentContainerLogs401), 404: apigen.PutAgentContainerLogs404, 429: later(apigen.PutAgentContainerLogs429)})
	}
	return apigen.PutAgentContainerLogs204(), nil
}
