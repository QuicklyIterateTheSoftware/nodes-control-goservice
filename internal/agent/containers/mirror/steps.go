package mirror

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/steps"
)

const (
	stepDaemon = steps.StepDaemon
	keepsOpen  = steps.KeepsOpen

	slotRelease, slotImageBuild = "RELEASE", "IMAGE_BUILD"
)

// busy is what runs on this node and reads through the mirror, for people; "" for nothing. What Docker does not say counts as running. Workspaces and agents do not count.
// An image build on the builder of the runner is not seen itself, but the step that waits for it is.
func (l *Loop) busy(ctx context.Context) string { return steps.Busy(ctx, l.docker) }

func step(rows [][]string, strict bool) string { return steps.Step(rows, strict) }
