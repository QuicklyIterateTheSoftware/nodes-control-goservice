package nodes

import (
	"context"
	"fmt"
	"regexp"
	"slices"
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

// ReportUsage passes on what the containers of a node use, and tells the open streams. No database has it here. What cannot be is left out and told in the log: a refusal would
// keep back the figures of all the others, and the agent would send the same again.
func (n *Nodes) ReportUsage(ctx context.Context, agent Agent, r apigen.AgentContainersUsage) error {
	all := r.Node != nil // in between there are only containers that ended
	r, wrong, err := saneUsage(r, n.now())
	if err != nil {
		return err
	}
	if len(wrong) > 0 && !is(r.Live) { // the report of the minute has the same, and says so
		n.Log.WarnContext(ctx, "figures of a node were left out", "node", agent.id, "count", len(wrong), "first", wrong[0])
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
	n.use.take(u, all)
	if n.Usage == nil || is(r.Live) {
		return nil
	}
	if err := n.Usage(ctx, u); err != nil {
		n.Log.WarnContext(ctx, "what the containers of a node use was not passed on", "node", node.TargetName, "error", err)
		return ErrUsageNotTaken
	}
	return nil
}

// saneUsage is the report without the entries that cannot be, and what was wrong with each.
func saneUsage(r apigen.AgentContainersUsage, now time.Time) (sane apigen.AgentContainersUsage, wrong []string, err error) {
	if len(r.Containers) > maxReportedThings {
		return r, nil, Invalid("%d containers, more than %d", len(r.Containers), maxReportedThings)
	}
	late := now.Add(5 * time.Minute)
	negative := func(values ...*int64) bool {
		return slices.ContainsFunc(values, func(v *int64) bool { return v != nil && *v < 0 })
	}
	if m := r.Node; m != nil && (negative(m.CpuMs, m.MemoryBytes, m.UsedBytes, m.ReadBytes, m.WriteBytes) || m.Cores != nil && *m.Cores < 1 || m.At.IsZero() || m.At.After(late)) {
		r.Node, wrong = nil, append(wrong, "node has a figure below 0, or no time that can be")
	}
	fault := func(c apigen.AgentContainerUsage) string {
		m := c.Memory
		switch {
		case !dockerID.MatchString(c.ID):
			return "id is no id of Docker"
		case c.Name == "" || len(c.Name) > 255:
			return "name has 1 to 255 bytes"
		case c.At.IsZero() || c.At.After(late):
			return "at is missing or of the future"
		case negative(m.CurrentBytes, m.AnonBytes, m.FileBytes, m.InUseBytes, m.HighestAnonBytes, m.HighestInUseBytes, m.PeakBytes, m.LimitBytes, &m.Kills, &m.LimitHits, &m.OutOfMemoryEvents, c.CpuMs),
			c.Disk != nil && negative(&c.Disk.ReadBytes, &c.Disk.WriteBytes):
			return "a figure is below 0"
		}
		for _, text := range []*string{c.Container, c.Consumer, c.Application, c.Service, c.Part, c.Version, c.Environment, c.Instance} {
			if text != nil && len(*text) > 255 {
				return "a label has more than 255 bytes"
			}
		}
		return ""
	}
	containers := make([]apigen.AgentContainerUsage, 0, len(r.Containers))
	for i, c := range r.Containers {
		if f := fault(c); f != "" {
			wrong = append(wrong, fmt.Sprintf("containers[%d]: %s", i, f))
			continue
		}
		containers = append(containers, c)
	}
	r.Containers = containers
	return r, wrong, nil
}

var dockerID = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
