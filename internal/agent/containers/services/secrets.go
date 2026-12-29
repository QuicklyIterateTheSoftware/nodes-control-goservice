package services

import (
	"context"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// sweepAge is how old a secret has to be: another manager, which has the work by now, makes them a moment before their service.
const sweepAge = 5 * time.Minute

// sweepSecrets removes the secrets that were made here and that nothing uses any more: no service of the swarm, no definition of the list, and no version that Swarm could still put back.
func (l *Loop) sweepSecrets(ctx context.Context) {
	again := func() { l.mu.Lock(); l.sweep = true; l.mu.Unlock() }
	l.mu.Lock()
	s := situation{it: &item{}, facts: l.facts}
	list := l.list
	l.mu.Unlock()
	// Without a service in the list another manager could be the one to act. The only one of a swarm clears up after its last service too.
	if s.facts.swarm == "" || list == nil || !acts(list) && s.facts.managers != 1 {
		again()
		return
	}
	made, err := l.docker.Secrets(ctx, labelID)
	if err != nil {
		again()
		return
	}
	// The services after the secrets: one that is made meanwhile is seen, or holds its secrets by the list.
	all, err := l.docker.Services(ctx)
	if err != nil {
		again()
		return
	}
	used, later := map[string]bool{}, false
	for _, one := range all {
		for _, id := range one.Spec.SecretIDs() {
			used[id] = true
		}
		if one.PreviousSpec == nil {
			continue
		}
		u := one.Update
		if u != nil && (u.State == engine.UpdateCompleted || u.State == engine.UpdateRollbackCompleted) {
			continue
		}
		if u == nil && l.host.Now().Sub(one.UpdatedAt) > lookEvery { // that replaced nothing
			continue
		}
		for _, id := range one.PreviousSpec.SecretIDs() {
			used[id], later = true, true
		}
	}
	for _, secret := range made {
		if used[secret.ID] || secret.Labels[labelID] != containers.MadeID(s.facts.swarm, containers.MadeSecret, secret.Name) || l.isNamed(secret.Name) {
			continue
		}
		if l.host.Now().Sub(secret.CreatedAt) < sweepAge {
			later = true
			continue
		}
		if ok, _ := l.mayWrite(ctx, &s); !ok {
			again()
			return
		}
		switch err := l.docker.RemoveSecret(ctx, secret.ID); {
		case err == nil:
			l.log.Info("a secret that nothing uses any more was removed", "secret", secret.Name)
		case !engine.IsInUse(err) && !engine.IsNotFound(err) && ctx.Err() == nil:
			l.log.Warn("a secret cannot be removed", "secret", secret.Name, "error", engine.Words(err))
			later = true
		}
	}
	if later {
		again()
	}
}

// acts reports whether a list has something to do with services, so that this node is the one to act.
func acts(list *control.WantedList) bool {
	return len(list.Services) > 0 || slices.ContainsFunc(list.Removals, func(m control.Removal) bool { return m.Kind == control.RemoveService })
}

// isNamed reports whether a wanted definition has a secret of this name, or one that is just being sent.
func (l *Loop) isNamed(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, w := range l.wanted {
		if w.Wanted != control.WantedRunning {
			continue
		}
		if slices.Contains(w.KeepSecrets, name) {
			return true
		}
		if w.Definition == nil {
			continue
		}
		for _, f := range w.Definition.SecretFiles {
			if f.Secret == name {
				return true
			}
		}
	}
	for _, it := range l.items {
		for _, one := range it.uses {
			if one == name {
				return true
			}
		}
	}
	return false
}
