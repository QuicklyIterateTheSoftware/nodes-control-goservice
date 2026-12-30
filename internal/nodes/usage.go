package nodes

import (
	"context"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// Owner is what a container belongs to: one pair for every container, by which its figures are read (nodes-146).
type Owner struct{ Kind, ID string }

// The kinds of an Owner.
const (
	// OwnerDeployment is an application that qits-deployments runs; the id is its name.
	OwnerDeployment = "deployment"
	// OwnerWorkspace has the id ws-<number>. An agent has no container of its own: it works in that of its workspace, with others maybe.
	OwnerWorkspace = "workspace"
	// OwnerRelease is a release request, not a step: a request has one container for many steps. The id is the request's name in qits-release's containers.
	OwnerRelease = "release"
	// OwnerOther has an id for people: what else is known by a name.
	OwnerOther = "other"
	// OwnerUnknown is a container without any label that says whose it is. The id is its name.
	OwnerUnknown = "unknown"
)

// UsageOf is the use of a node's containers, each with its owner, in the order of the report.
type UsageOf struct {
	NodeID, Node string
	Machine      *apigen.AgentMachineUsage
	Containers   []apigen.AgentContainerUsage
	Owners       []Owner
}

// ErrUsageNotTaken is of figures that the agent has to send again.
var ErrUsageNotTaken = refusal("unavailable", "qits-observability did not take the figures; they are to be sent again")

var (
	workspaceReference = regexp.MustCompile(`^(ws-[0-9]+)( .*)?$`)
	releaseReference   = regexp.MustCompile(`^(.+)-c[0-9]+$`)
)

// containerOwner works the pair out of the labels and of the reference that the consumer gave. Neither qits-workspaces nor qits-release has to say more than they do.
func containerOwner(c apigen.AgentContainerUsage, consumer, reference string) Owner {
	switch {
	case c.Application != nil:
		return Owner{OwnerDeployment, *c.Application}
	case consumer == "qits-workspaces" && workspaceReference.MatchString(reference): // "ws-7 preparation" is of the workspace too
		return Owner{OwnerWorkspace, workspaceReference.FindStringSubmatch(reference)[1]}
	case consumer == "qits-release" && releaseReference.MatchString(reference):
		return Owner{OwnerRelease, releaseReference.FindStringSubmatch(reference)[1]}
	case consumer != "":
		return Owner{OwnerOther, strings.TrimSpace(consumer + " " + reference)}
	case c.Part != nil:
		return Owner{OwnerOther, "nodes " + *c.Part}
	case c.Service != nil:
		return Owner{OwnerOther, *c.Service}
	}
	return Owner{OwnerUnknown, c.Name}
}

// ReportUsage passes on what the containers of a node use. Nothing of it is kept here.
func (n *Nodes) ReportUsage(ctx context.Context, agent Agent, r apigen.AgentContainersUsage) error {
	if err := validUsage(r, n.now()); err != nil {
		return err
	}
	if n.Usage == nil {
		return nil
	}
	q := store.New(n.Pool)
	node, err := q.GetNode(ctx, agent.id)
	if err != nil {
		return err
	}
	rows, err := q.ListContainerReferences(ctx, agent.id)
	if err != nil {
		return err
	}
	known := make(map[string]store.ListContainerReferencesRow, len(rows))
	for _, row := range rows {
		known[row.ID] = row
	}
	u := UsageOf{NodeID: agent.id, Node: node.TargetName, Machine: r.Node, Containers: r.Containers, Owners: make([]Owner, len(r.Containers))}
	for i, c := range r.Containers {
		var consumer, reference string
		if c.Consumer != nil {
			consumer = *c.Consumer // of one that is given up only this label is left
		}
		if c.Container != nil {
			if row, ok := known[*c.Container]; ok {
				if consumer = row.Consumer; row.Reference != nil {
					reference = *row.Reference
				}
			}
		}
		u.Owners[i] = containerOwner(c, consumer, reference)
	}
	if err := n.Usage(ctx, u); err != nil {
		n.Log.WarnContext(ctx, "what the containers of a node use was not passed on", "node", node.TargetName, "error", err)
		return ErrUsageNotTaken
	}
	return nil
}

func validUsage(r apigen.AgentContainersUsage, now time.Time) error {
	if len(r.Containers) > maxReportedThings {
		return Invalid("%d containers, more than %d", len(r.Containers), maxReportedThings)
	}
	late := now.Add(5 * time.Minute)
	negative := func(values ...*int64) bool {
		for _, v := range values {
			if v != nil && *v < 0 {
				return true
			}
		}
		return false
	}
	if m := r.Node; m != nil && (negative(m.CpuMs, m.MemoryBytes, m.UsedBytes, m.ReadBytes, m.WriteBytes) || m.Cores != nil && *m.Cores < 1 || m.At.After(late)) {
		return Invalid("node has a figure below 0, or is of the future")
	}
	for i, c := range r.Containers {
		m := c.Memory
		switch {
		case !dockerID.MatchString(c.ID):
			return Invalid("containers[%d].id is no id of Docker", i)
		case c.Name == "" || len(c.Name) > 255:
			return Invalid("containers[%d].name has 1 to 255 bytes", i)
		case c.At.IsZero() || c.At.After(late):
			return Invalid("containers[%d].at is missing or of the future", i)
		case negative(m.CurrentBytes, m.AnonBytes, m.FileBytes, m.InUseBytes, m.HighestAnonBytes, m.HighestInUseBytes, m.PeakBytes, m.LimitBytes, &m.Kills, &m.LimitHits, &m.OutOfMemoryEvents, c.CpuMs),
			c.Disk != nil && negative(&c.Disk.ReadBytes, &c.Disk.WriteBytes):
			return Invalid("containers[%d] has a figure below 0", i)
		}
		for _, text := range []*string{c.Container, c.Consumer, c.Application, c.Service, c.Part, c.Version, c.Environment, c.Instance} {
			if text != nil && len(*text) > 255 {
				return Invalid("a name of containers[%d] has more than 255 bytes", i)
			}
		}
	}
	return nil
}

var dockerID = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
