package mirror

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// What runs in the containers for releases is told from outside, as the runner of qits-system does it (internal/leases/steps.go there, qits-5338): docker top is the ps of the
// machine, so nothing enters a container. A step is a child of the step daemon, which starts nothing else.
const (
	// stepDaemon is the command line of the step daemon of qits-release-service.
	stepDaemon = "/usr/local/bin/qits-release-service step-daemon"
	// keepsOpen is what keeps a lease without a daemon open.
	keepsOpen = "tail -f /dev/null"
	columns   = "pid,ppid,stat,args"
	// looksAtOnce bounds the calls that one look makes at the same time.
	looksAtOnce = 8

	slotRelease, slotImageBuild = "RELEASE", "IMAGE_BUILD"
)

// busy is what runs on this node and reads through the mirror, for people; "" for nothing. What Docker does not say counts as running. Workspaces and agents do not count.
// An image build on the builder of the runner is not seen itself, but the step that waits for it is.
func (l *Loop) busy(ctx context.Context) string {
	all, err := l.docker.Containers(ctx)
	if err != nil {
		return "it is not known what runs: " + err.Error()
	}
	var wg sync.WaitGroup
	slots, found := make(chan struct{}, looksAtOnce), make([]string, len(all))
	for i, c := range all {
		if c.State != engine.StateRunning {
			continue
		}
		name, strict := c.ID[:min(12, len(c.ID))], false
		if len(c.Names) > 0 {
			name = c.Names[0]
		}
		if lease := c.Labels[labelLease]; lease != "" {
			switch c.Labels[labelSlotType] {
			case slotImageBuild:
				return "the image build of lease " + lease + " runs"
			case slotRelease, "":
				strict = true
			default:
				continue
			}
		} else if c.Labels[labelNode] == "" {
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			rows, err := l.docker.Top(ctx, c.ID, columns)
			switch {
			case engine.IsNoContainer(err), engine.IsConflict(err): // it has ended since
			case err != nil:
				found[i] = "it is not known what runs in " + name + ": " + err.Error()
			default:
				if what := step(rows, strict); what != "" {
					found[i] = fmt.Sprintf("%s runs in %s", what, name)
				}
			}
		})
	}
	wg.Wait()
	for _, what := range found {
		if what != "" {
			return what
		}
	}
	return ""
}

type process struct{ pid, parent, line string }

// processes are those of an answer of docker top that have not ended.
func processes(rows [][]string) (all []process) {
	for _, r := range rows {
		if strings.ContainsAny(r[2][:min(1, len(r[2]))], "ZX") && !strings.Contains(r[2], "l") { // it has ended, unless it has threads left
			continue
		}
		all = append(all, process{r[0], r[1], strings.Join(strings.Fields(r[3]), " ")})
	}
	return all
}

// forSteps is whether a container is there for its step daemon: that is its command, right below Docker's own first process if it has one. qits-release starts its preparers and the
// containers of its requests that way. In its image builder the daemon is only a helper of the command, and elsewhere somebody may have started one by hand: both have a parent there.
func forSteps(rows [][]string) bool {
	all := processes(rows)
	return slices.ContainsFunc(all, func(p process) bool {
		return p.line == stepDaemon && !slices.ContainsFunc(all, func(q process) bool { return q.pid == p.parent && !initial(q.line) })
	})
}

// step is what runs beside a step daemon, "" for nothing. In a lease for releases (strict) also what runs without one counts: its steps outlive it. No answer has any of a command line.
func step(rows [][]string, strict bool) string {
	all := processes(rows)
	var daemons []string
	for _, p := range all {
		if p.line == stepDaemon {
			daemons = append(daemons, p.pid)
		}
	}
	for _, p := range all {
		if len(daemons) > 0 {
			if slices.Contains(daemons, p.parent) {
				return "a step"
			}
			continue
		}
		if strict && p.line != keepsOpen && !initial(p.line) {
			return "a process without a step daemon"
		}
	}
	return ""
}

// initial is Docker's own first process, whose arguments are the container's command.
func initial(line string) bool {
	args := strings.Fields(line)
	return len(args) > 1 && path.Base(args[0]) == "docker-init" && args[1] == "--"
}
