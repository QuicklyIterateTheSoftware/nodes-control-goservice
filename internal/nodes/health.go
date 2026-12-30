package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// What a node's agent finds wrong with its machine (nodes-145, docs/contract.md section 14.14). While there is something, the node gets no new container:
// placement.go asks for that. Nothing that runs is touched by it, and nothing of the swarm services.

const (
	maxHealthProblems = 8
	// healthDocker is the one check that is made here, of what the agent has always said: that its Docker does not answer.
	healthDocker = "docker"
)

func cleanHealth(all []apigen.HealthProblem) ([]apigen.HealthProblem, error) {
	if len(all) > maxHealthProblems {
		return nil, Invalid("health has more than %d entries", maxHealthProblems)
	}
	for i := range all {
		p := &all[i]
		text := oneLine(&p.Problem, maxContainerProblem)
		if !printable(p.Check, 32) || text == nil {
			return nil, Invalid("an entry of health has no check or no problem")
		}
		p.Problem = *text
	}
	return all, nil
}

// takeHealth takes over what is wrong. The time stays as long as the same checks fail. news: other checks fail than before.
func (n *Nodes) takeHealth(ctx context.Context, w *work, was store.DockerAgent, r apigen.AgentContainerReport) (news bool, _ error) {
	now := slices.Clone(r.Health)
	if r.Docker == nil && was.DockerVersion == nil && was.Architecture == nil {
		now = nil // there never was a Docker, which is no fault
	} else if r.Docker == nil {
		now = append([]apigen.HealthProblem{{Check: healthDocker, Problem: "Docker does not answer"}}, now...)
	}
	before, err := problemsOf(was.Health)
	if err != nil {
		return false, err
	}
	news = !slices.EqualFunc(before, now, func(a, b apigen.HealthProblem) bool { return a.Check == b.Check })
	row := store.SetHealthParams{NodeID: was.NodeID}
	if len(now) > 0 {
		if row.Health, err = json.Marshal(now); err != nil {
			return false, err
		}
		row.HealthSince = was.HealthSince
		if news || row.HealthSince == nil {
			row.HealthSince = new(n.now())
		}
	}
	if !news && slices.Equal(before, now) {
		return false, nil
	}
	if news {
		n.Log.InfoContext(ctx, "the health of a node is another", "node", was.NodeID, "problems", now)
	}
	return news, w.SetHealth(ctx, row)
}

func problemsOf(raw []byte) (out []apigen.HealthProblem, err error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	return out, json.Unmarshal(raw, &out)
}

// healthOf is what is wrong with a node, nil for nothing.
func healthOf(raw []byte, since *time.Time) *apigen.NodeHealth {
	all, err := problemsOf(raw)
	if err != nil || len(all) == 0 || since == nil {
		return nil // the row was written here
	}
	texts := make([]string, len(all))
	for i, p := range all {
		texts[i] = p.Problem
	}
	return &apigen.NodeHealth{Since: *since, Reason: strings.Join(texts, "; "), Problems: all}
}

// unwell is why a node gets no new container although it is there, "" when nothing is wrong.
func unwell(room store.ListRoomsRow) string {
	h := healthOf(room.Health, room.HealthSince)
	if h == nil {
		return ""
	}
	return "its health check fails: " + h.Reason
}

// withUnwell adds to a no-space which nodes would be there but for their health.
func withUnwell(refused error, rooms []store.ListRoomsRow, need needs, now time.Time) error {
	as, ok := refused.(*Refusal)
	if !ok || as.Code != codeNoSpace {
		return refused
	}
	for _, room := range rooms {
		if why := unwell(room); why != "" && lacks(room, need) == "" && !isAway(room, now) {
			as.Message += ". The node " + room.TargetName + " takes nothing new: " + why
		}
	}
	return refused
}
