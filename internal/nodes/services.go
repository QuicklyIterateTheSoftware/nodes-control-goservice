package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// maxServiceBytes bounds the services of one swarm together. The agent refuses a wanted list of more than 16 MiB, in which
	// the containers of the node may take maxWantedBytes.
	maxServiceBytes = 12 << 20
	// keptResults is how many generations of a service keep their result.
	keptResults = 20
)

// The refusals of services.
var (
	ErrUnknownService     = refusal("unknown-service", "no such service: nobody requested it, or it was removed or handed back and is gone")
	ErrServiceEnded       = refusal("ended", "the service with this id is being removed or handed back: after a removal take a new id")
	ErrUpdateRunning      = refusal("update-running", "the generation before has no result yet, and this cannot overtake it: ask again when it has")
	errServicesFull       = refusal("too-large", "the definitions of the services in this swarm are together larger than its agent reads")
	errNoManagerKey       = refusal("swarm-away", "no manager of the swarm has ever reported a key that the secrets could be sealed with")
	errNameFixed          = refusal("name-fixed", "the service has another name or is in another swarm, and neither can change")
	errNotTaken           = refusal("name-fixed", "the takeover of this service failed, so it has no name: hand it back, and take it over with a new id")
	errAgentNoDirectories = refusal("agent-too-old", "the agent of the swarm's acting manager does not support service directories yet: ask again when it is updated")
)

const abilityServiceDirectories = "service-directories"

func (w *work) service(ctx context.Context, raw string) (store.Service, error) {
	return service(ctx, w.Queries, raw)
}

func service(ctx context.Context, q *store.Queries, raw string) (none store.Service, _ error) {
	id, ok := containerID(raw)
	if !ok {
		return none, ErrUnknownService
	}
	s, err := q.GetService(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, ErrUnknownService
	}
	return s, err
}

func ended(s store.Service) bool { return s.Wanted != apigen.ServiceWantedRunning.String() }

// changeSwarm is the revision of this write, for the wanted list of whoever acts for the swarm. While nobody does, the
// list waits here with it.
func (w *work) changeSwarm(ctx context.Context, swarm string) (int64, error) {
	s, err := w.GetSwarm(ctx, swarm)
	if err != nil {
		return 0, err
	}
	if s.ActingNode == nil {
		return w.bump(ctx)
	}
	return w.change(ctx, *s.ActingNode)
}

// next makes a generation follow the present one, or refuses: what has begun is never overtaken. s has the new one then.
func (n *Nodes) next(ctx context.Context, w *work, s *store.Service, operation apigen.ServiceOperation, deployment, by string) error {
	before, err := w.GetServiceResult(ctx, store.GetServiceResultParams{ServiceID: s.ID, Generation: s.Generation})
	if err != nil {
		return err
	}
	pending := before.Outcome == apigen.ServiceOutcomePending.String()
	switch {
	case pending && (s.Begun || s.Name == nil): // whatever comes after a takeover needs it: it is not overtaken either
		return ErrUpdateRunning
	case pending && operation != apigen.ServiceOperationDeploy:
		// Only a definition is complete. A restart or a scale starts from what is in Swarm, so what it overtook would be lost.
		return ErrUpdateRunning
	case s.Name == nil:
		return errNotTaken
	case pending:
		if err := n.supersede(ctx, w, *s); err != nil {
			return err
		}
	}
	revision, err := w.changeSwarm(ctx, s.SwarmID)
	if err != nil {
		return err
	}
	if err := w.KeepWhatRan(ctx, s.ID); err != nil {
		return err
	}
	s.Generation, s.Operation, s.Deployment, s.Begun = s.Generation+1, operation.String(), orNil(deployment), false
	n.Log.InfoContext(ctx, "a service has a new generation", "service", s.ID, "swarm", s.SwarmID, "name", *s.Name, "generation", s.Generation,
		"operation", s.Operation, "deployment", deployment, "by", by)
	if err := w.NextService(ctx, store.NextServiceParams{ID: s.ID, Generation: s.Generation, Operation: s.Operation, Deployment: s.Deployment,
		RequestedAt: n.now(), RequestedBy: by, ChangedRevision: revision}); err != nil {
		return err
	}
	return n.openResult(ctx, w, *s, by)
}

func (n *Nodes) supersede(ctx context.Context, w *work, s store.Service) error {
	_, err := w.SettleService(ctx, store.SettleServiceParams{ServiceID: s.ID, Generation: s.Generation, Outcome: apigen.ServiceOutcomeSuperseded.String(),
		FailedTasks: []byte("[]"), At: n.now()})
	return err
}

func (n *Nodes) openResult(ctx context.Context, w *work, s store.Service, by string) error {
	if err := w.InsertServiceResult(ctx, store.InsertServiceResultParams{ServiceID: s.ID, Generation: s.Generation, Operation: s.Operation,
		Deployment: s.Deployment, RequestedAt: n.now(), RequestedBy: by}); err != nil {
		return err
	}
	return w.DropOldServiceResults(ctx, store.DropOldServiceResultsParams{ServiceID: s.ID, Generation: s.Generation - keptResults})
}

// owned makes a service without an owner that of the service that defines it or takes it over; service is "" for anybody else.
func (w *work) owned(ctx context.Context, id, service string) error {
	if service == "" {
		return nil
	}
	return w.SetServiceOwner(ctx, store.SetServiceOwnerParams{ID: id, Owner: service})
}

// PutService takes a request for the service id. created says whether it was unknown. callerProject is the caller's token
// service_project, "" for none. service is the caller when it is a service that calls for itself, else "".
func (n *Nodes) PutService(ctx context.Context, rawID string, r apigen.ServiceRequest, by, callerProject, service string) (out apigen.Service, created bool, err error) {
	id, ok := containerID(rawID)
	if !ok {
		return out, false, Invalid("the id of a service is a UUID, which the caller chooses")
	}
	if err := validService(r); err != nil {
		return out, false, err
	}
	project, err := n.serviceDirectoryAccess(r, callerProject, service)
	if err != nil {
		return out, false, err
	}
	err = n.work(ctx, func(w *work) error {
		s, err := w.GetService(ctx, id)
		created = errors.Is(err, pgx.ErrNoRows)
		if err != nil && !created {
			return err
		}
		if err := n.request(ctx, w, id, s, created, r, project, by, service); err != nil {
			return err
		}
		if err := w.owned(ctx, id, service); err != nil {
			return err
		}
		out, err = n.serviceView(ctx, w.Queries, id)
		return err
	})
	return out, created && err == nil, err
}

func (n *Nodes) request(ctx context.Context, w *work, id string, s store.Service, created bool, r apigen.ServiceRequest, project, by, service string) error {
	if !created && ended(s) {
		return ErrServiceEnded
	}
	same := false
	if s.RequestMac != nil {
		sum, err := markService(s.Salt, r)
		if err != nil {
			return err
		}
		// After a change of the replicas both numbers are the same request, as it is with the memory of a container.
		same = slices.Equal(sum, s.RequestMac) && (*r.Replicas == *s.AskedReplicas || *r.Replicas == *s.Replicas)
	}
	if same && r.Swarm == s.AskedSwarm && r.Node == s.AskedNode {
		return nil // also when a target has another name since
	}
	if !created {
		if done, err := w.decided(ctx, id, r.Deployment); err != nil {
			return err
		} else if done != nil {
			n.Log.InfoContext(ctx, "a definition is not taken, as its deployment has a result already", "service", id, "deployment", r.Deployment,
				"generation", done.Generation, "outcome", done.Outcome, "by", by)
			return nil
		}
	}
	swarm, err := findSwarm(ctx, w.Queries, r.Swarm)
	if err != nil {
		return err
	}
	if !created && (swarm.ID != s.SwarmID || s.Name != nil && r.Name != *s.Name) {
		return errNameFixed
	}
	var node *string
	if r.Node != "" {
		found, err := memberOf(ctx, w.Queries, swarm.ID, r.Node)
		if err != nil {
			return err
		}
		node = &found
	}
	if same {
		was, err := definitionOf(s)
		if err != nil {
			return err
		}
		if deref(node) == deref(was.Node) {
			return nil
		}
	}
	d := define(r, project, swarm.ID, node)
	if len(d.Directories) > 0 {
		if err := w.hasServiceDirectories(ctx, swarm); err != nil {
			return err
		}
		if conflicts, err := w.directoryConflicts(ctx, swarm.ID, id, d, nil); err != nil {
			return err
		} else if len(conflicts) > 0 {
			return refusal("directory-in-use", "%s", conflicts[0])
		}
	}
	// It is looked at before anything changes, and said last: whoever waits for a result has to hear that.
	no, err := n.serviceRoom(ctx, w, askedOf(id, or(s.Owner, service), swarm.ID, d))
	if err != nil {
		return err
	}
	if created {
		if s, err = n.firstRequest(ctx, w, id, swarm.ID, r, by); err != nil {
			return err
		}
	} else if err := n.next(ctx, w, &s, apigen.ServiceOperationDeploy, r.Deployment, by); err != nil {
		return err
	}
	if no != nil {
		return no
	}
	return n.define(ctx, w, s, r, d)
}

// decided is the result of a deployment whose definition was tried already, nil when it is to be tried: whoever lost the answer or the result asks again, and may say
// it in other words then (nodes-127). Only what was healthy last can come back by its own name over a definition that failed, as nothing good may run.
// A superseded result counts only when the deployment has no other one: nobody began that request, so it takes nothing away from an earlier result (nodes-141).
func (w *work) decided(ctx context.Context, id, deployment string) (*store.ServiceResult, error) {
	results, err := w.ListServiceResults(ctx, id) // the newest first
	if err != nil {
		return nil, err
	}
	results = slices.DeleteFunc(results, func(r store.ServiceResult) bool { return r.Operation != apigen.ServiceOperationDeploy.String() })
	of := func(r store.ServiceResult) bool { return r.ReturnsTo == nil && deref(r.Deployment) == deployment }
	i := slices.IndexFunc(results, func(r store.ServiceResult) bool {
		return of(r) && r.Outcome != apigen.ServiceOutcomeSuperseded.String()
	})
	if i < 0 {
		i = slices.IndexFunc(results, of)
	}
	switch {
	case i < 0 || results[i].Outcome == apigen.ServiceOutcomePending.String():
		return nil, nil
	case results[i].Outcome == apigen.ServiceOutcomeHealthy.String() && results[0].Outcome == apigen.ServiceOutcomeFailed.String() &&
		healthyLast(results, deployment):
		return nil, nil
	}
	return &results[i], nil
}

// healthyLast reports whether a deployment has the last healthy definition that was requested, or the one that a later rollback put back (nodes-134). Both count: a consumer
// that did not hear of the rollback still asks for the first. The results are those of definitions, the newest first.
func healthyLast(results []store.ServiceResult, deployment string) bool {
	healthy := func(r store.ServiceResult) bool { return r.Outcome == apigen.ServiceOutcomeHealthy.String() }
	requested := slices.IndexFunc(results, func(r store.ServiceResult) bool { return healthy(r) && r.ReturnsTo == nil })
	if requested >= 0 && deref(results[requested].Deployment) == deployment {
		return true
	}
	ran := slices.IndexFunc(results, healthy)
	for ran >= 0 && results[ran].ReturnsTo != nil { // to an earlier one each time, which can be a rollback too
		to := *results[ran].ReturnsTo
		ran = slices.IndexFunc(results, func(r store.ServiceResult) bool { return r.Generation == to })
	}
	return ran >= 0 && deref(results[ran].Deployment) == deployment
}

// memberOf is the id in a swarm of a node that a request names.
func memberOf(ctx context.Context, q *store.Queries, swarm, target string) (string, error) {
	node, err := find(ctx, q, target)
	if err != nil {
		return "", err
	}
	members, err := q.ListSwarmNodes(ctx, &swarm)
	if err != nil {
		return "", err
	}
	for _, m := range members {
		if m.NodeID != nil && *m.NodeID == node.ID {
			return m.ID, nil
		}
	}
	return "", Invalid("node is %s, which is not in the swarm", node.TargetName)
}

// firstRequest makes the entry of a service that is unknown here.
func (n *Nodes) firstRequest(ctx context.Context, w *work, id, swarm string, r apigen.ServiceRequest, by string) (none store.Service, _ error) {
	was, err := w.leftOf(ctx, id)
	if err != nil {
		return none, err
	}
	if was != nil && there(*was) && (was.SwarmID != swarm || was.Name != r.Name) {
		return none, errNameFixed
	}
	if err := w.nameFree(ctx, swarm, r.Name); err != nil {
		return none, err
	}
	s := store.Service{ID: id, SwarmID: swarm, Name: &r.Name, Consumer: r.Consumer, Operation: apigen.ServiceOperationDeploy.String(), Deployment: &r.Deployment,
		Generation: after(was), AskedSwarm: r.Swarm}
	return s, n.insertService(ctx, w, s, by)
}

// after is the first generation of a service, or the one after what a lost database has left of it: its agent leaves a
// service alone whose generation is a later one.
func after(was *store.ReportedService) int64 {
	if was == nil {
		return 1
	}
	return was.Generation + 1
}

func (n *Nodes) insertService(ctx context.Context, w *work, s store.Service, by string) error {
	revision, err := w.changeSwarm(ctx, s.SwarmID)
	if err != nil {
		return err
	}
	n.Log.InfoContext(ctx, "a service is requested", "service", s.ID, "swarm", s.SwarmID, "name", deref(s.Name), "application", deref(s.Application),
		"consumer", s.Consumer, "generation", s.Generation, "operation", s.Operation, "deployment", deref(s.Deployment), "by", by)
	if err := w.InsertService(ctx, store.InsertServiceParams{ID: s.ID, SwarmID: s.SwarmID, Name: s.Name, Application: s.Application, Consumer: s.Consumer,
		Generation: s.Generation, Operation: s.Operation, Deployment: s.Deployment, AskedSwarm: s.AskedSwarm, RequestedAt: n.now(), RequestedBy: by,
		ChangedAt: n.now(), ChangedRevision: revision}); err != nil {
		return err
	}
	return n.openResult(ctx, w, s, by)
}

// leftOf is what a swarm still has of a service that is unknown here, nil for nothing. One that is being removed is refused.
func (w *work) leftOf(ctx context.Context, id string) (*store.ReportedService, error) {
	removals, err := w.ListOrphanRemovals(ctx)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(removals, func(r store.OrphanRemoval) bool { return r.ID == id }) {
		return nil, ErrServiceEnded
	}
	reported, err := w.ListReportedServices(ctx, &id)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(reported, there); i >= 0 {
		return &reported[i], nil
	}
	if len(reported) > 0 {
		return &reported[0], nil // gone, but its agent still has notes of its generations
	}
	return nil, nil
}

// nameFree refuses a name that another service here has, also one that is still being removed.
func (w *work) nameFree(ctx context.Context, swarm, name string) error {
	others, err := w.ListServicesOf(ctx, swarm)
	if err != nil {
		return err
	}
	for _, s := range others {
		if s.Name != nil && *s.Name == name {
			return refusal("name-taken", "the service %s has this name in the swarm", s.ID)
		}
	}
	return nil
}

// hasServiceDirectories refuses requests with directories when the swarm's acting manager lacks the service-directories ability.
func (w *work) hasServiceDirectories(ctx context.Context, swarm store.Swarm) error {
	if swarm.ActingNode == nil {
		return nil
	}
	agent, err := w.GetDockerAgent(ctx, *swarm.ActingNode)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !slices.Contains(agent.ServiceAbilities, abilityServiceDirectories) {
		return errAgentNoDirectories
	}
	return nil
}

// directoryConflicts reports active services in the same swarm that already mount a directory in d without both setting shared: true.
func (w *work) directoryConflicts(ctx context.Context, swarm, selfID string, d apigen.ServiceDefinition, replaces []string) ([]string, error) {
	if len(d.Directories) == 0 {
		return nil, nil
	}
	others, err := w.ListServicesOf(ctx, swarm)
	if err != nil {
		return nil, err
	}
	var conflicts []string
	for _, other := range others {
		if other.ID == selfID || ended(other) {
			continue
		}
		if other.Name != nil && slices.Contains(replaces, *other.Name) {
			continue
		}
		od, err := definitionOf(other)
		if err != nil {
			return nil, err
		}
		if od == nil {
			continue
		}
		otherDirs := map[string]bool{}
		for _, dir := range od.Directories {
			if prev, exists := otherDirs[dir.Source]; exists {
				otherDirs[dir.Source] = prev && dir.Shared
			} else {
				otherDirs[dir.Source] = dir.Shared
			}
		}
		for _, b := range od.Binds {
			otherDirs[b.Source] = false
		}
		for _, dir := range d.Directories {
			otherShared, mounted := otherDirs[dir.Source]
			if mounted && !(dir.Shared && otherShared) {
				conflicts = append(conflicts, "the directory "+dir.Source+" is already in use by service "+deref(other.Name)+" ("+other.ID+"): set shared on both services to share it")
			}
		}
	}
	return conflicts, nil
}

// define stores the definition of the present generation. Its secrets are sealed for every manager that is known now, as
// any of them can become the one that acts.
func (n *Nodes) define(ctx context.Context, w *work, s store.Service, r apigen.ServiceRequest, d apigen.ServiceDefinition) error {
	spec, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if err := w.keepVersion(ctx, s); err != nil {
		return err
	}
	if err := w.DeleteServiceSecrets(ctx, s.ID); err != nil {
		return err
	}
	size := len(spec) + 1024
	if hasSecrets(r) {
		managers, err := w.ListManagers(ctx, &s.SwarmID)
		if err != nil {
			return err
		}
		most := 0
		for _, m := range managers {
			if m.SealingKey == nil {
				continue
			}
			closed, err := sealService(n.Random, *m.SealingKey, r)
			if err != nil {
				return err
			}
			if err := w.PutServiceSecret(ctx, store.PutServiceSecretParams{ServiceID: s.ID, NodeID: m.NodeID, Sealed: closed.box, SealedFor: *closed.key}); err != nil {
				return err
			}
			most = max(most, len(closed.box))
		}
		if most == 0 {
			return errNoManagerKey
		}
		size += most * 4 / 3
	}
	if err := w.fits(ctx, s, int64(size)); err != nil {
		return err
	}
	salt, err := newSalt(n.Random)
	if err != nil {
		return err
	}
	sum, err := markService(salt, r)
	if err != nil {
		return err
	}
	return w.DefineService(ctx, store.DefineServiceParams{ID: s.ID, Spec: spec, Consumer: r.Consumer, VolumeNames: volumesOf(d),
		SecretNames: secretNames(r.Secrets), AskedSwarm: r.Swarm, AskedNode: r.Node, Salt: salt, RequestMac: sum, Replicas: *r.Replicas})
}

// definitionOf is the last definition of a service, nil before the first one. The replicas are those that are wanted now.
func definitionOf(s store.Service) (*apigen.ServiceDefinition, error) {
	if s.Spec == nil {
		return nil, nil
	}
	var d apigen.ServiceDefinition
	if err := json.Unmarshal(s.Spec, &d); err != nil {
		return nil, err
	}
	d.Replicas = or(s.Replicas, d.Replicas)
	return &d, nil
}

// changeService is a write that ends with the service as it is then.
func (n *Nodes) changeService(ctx context.Context, id string, do func(*work, store.Service) error) (out apigen.Service, err error) {
	err = n.work(ctx, func(w *work) error {
		s, err := w.service(ctx, id)
		if err != nil {
			return err
		}
		if ended(s) {
			return ErrServiceEnded
		}
		if err := do(w, s); err != nil {
			return err
		}
		out, err = n.serviceView(ctx, w.Queries, s.ID)
		return err
	})
	return out, err
}

func validWord(deployment string) error {
	if deployment != "" && !printable(deployment, maxDeployment) {
		return Invalid("deployment is not 1 to %d printable characters", maxDeployment)
	}
	return nil
}

// again reports whether the present generation is that of the same call.
func again(s store.Service, operation apigen.ServiceOperation, deployment string) bool {
	return deployment != "" && s.Operation == operation.String() && deref(s.Deployment) == deployment
}

// RestartService replaces the tasks of a service. Without a deployment each call does.
func (n *Nodes) RestartService(ctx context.Context, id, deployment, by string) (none apigen.Service, _ error) {
	if err := validWord(deployment); err != nil {
		return none, err
	}
	return n.changeService(ctx, id, func(w *work, s store.Service) error {
		if again(s, apigen.ServiceOperationRestart, deployment) {
			return nil
		}
		return n.next(ctx, w, &s, apigen.ServiceOperationRestart, deployment, by)
	})
}

// PutServiceReplicas scales a service. Its definition has the new number from then on.
func (n *Nodes) PutServiceReplicas(ctx context.Context, id string, replicas *int32, deployment, by string) (none apigen.Service, _ error) {
	if err := firstOf(validReplicas(replicas), validWord(deployment)); err != nil {
		return none, err
	}
	return n.changeService(ctx, id, func(w *work, s store.Service) error {
		if s.Replicas != nil && *s.Replicas == *replicas && (deployment == "" || again(s, apigen.ServiceOperationScale, deployment)) {
			return nil
		}
		no, err := n.scaleRoom(ctx, w, s, *replicas)
		if err != nil {
			return err
		}
		if err := n.next(ctx, w, &s, apigen.ServiceOperationScale, deployment, by); err != nil {
			return err
		}
		if no != nil {
			return no
		}
		return w.SetServiceReplicas(ctx, store.SetServiceReplicasParams{ID: s.ID, Replicas: *replicas})
	})
}

// TakeOverService makes an entry for a service that somebody else started. Whether there is one, its agent says.
func (n *Nodes) TakeOverService(ctx context.Context, rawID string, r apigen.ServiceTakeover, by, service string) (out apigen.Service, created bool, err error) {
	id, ok := containerID(rawID)
	switch {
	case !ok:
		return out, false, Invalid("the id of a service is a UUID, which the caller chooses")
	case !printable(r.Consumer, 128):
		return out, false, Invalid("consumer is not 1 to 128 printable characters")
	case r.Swarm == "":
		return out, false, Invalid("swarm is missing: the id of the swarm, or a node that is a manager in it")
	case !printable(r.Application, 255):
		return out, false, Invalid("application is not 1 to 255 printable characters")
	}
	err = n.work(ctx, func(w *work) error {
		s, err := w.GetService(ctx, id)
		created = errors.Is(err, pgx.ErrNoRows)
		if err != nil && !created {
			return err
		}
		if err := n.takeOver(ctx, w, id, s, created, r, by); err != nil {
			return err
		}
		if err := w.owned(ctx, id, service); err != nil {
			return err
		}
		out, err = n.serviceView(ctx, w.Queries, id)
		return err
	})
	return out, created && err == nil, err
}

func (n *Nodes) takeOver(ctx context.Context, w *work, id string, s store.Service, created bool, r apigen.ServiceTakeover, by string) error {
	if !created {
		switch {
		case ended(s):
			return ErrServiceEnded
		case s.Application == nil:
			return refusal("name-taken", "this id is that of a service that was requested: take another one")
		case *s.Application != r.Application:
			return refusal("name-fixed", "this id has taken over another service")
		case r.Swarm == s.AskedSwarm:
			return nil
		}
	}
	swarm, err := findSwarm(ctx, w.Queries, r.Swarm)
	if err != nil {
		return err
	}
	if !created {
		if swarm.ID != s.SwarmID {
			return errNameFixed
		}
		return nil
	}
	others, err := w.ListServicesOf(ctx, swarm.ID)
	if err != nil {
		return err
	}
	for _, o := range others {
		if deref(o.Application) == r.Application {
			return refusal("name-taken", "the service %s has taken it over already", o.ID)
		}
	}
	unmanaged, err := w.ListUnmanagedServices(ctx, &swarm.ID)
	if err != nil {
		return err
	}
	for _, u := range unmanaged {
		if u.Application == r.Application {
			if err := w.nameFree(ctx, swarm.ID, u.Name); err != nil {
				return err
			}
		}
	}
	was, err := w.leftOf(ctx, id)
	if err != nil {
		return err
	}
	if was != nil && there(*was) && was.SwarmID != swarm.ID {
		return errNameFixed
	}
	return n.insertService(ctx, w, store.Service{ID: id, SwarmID: swarm.ID, Application: &r.Application, Consumer: r.Consumer, Generation: after(was),
		Operation: apigen.ServiceOperationTakeover.String(), AskedSwarm: r.Swarm}, by)
}

// RemoveService removes a service from its swarm.
func (n *Nodes) RemoveService(ctx context.Context, id, by string) (*apigen.Service, error) {
	return n.endService(ctx, id, apigen.ServiceWantedEnded, by)
}

// HandBackService leaves a service alone again. It runs on.
func (n *Nodes) HandBackService(ctx context.Context, id, by string) (*apigen.Service, error) {
	return n.endService(ctx, id, apigen.ServiceWantedReleased, by)
}

// endService ends the entry of a service once its manager has confirmed it. The answer is nil when nobody has to: no manager
// ever heard of it, or no node is in its swarm any more.
func (n *Nodes) endService(ctx context.Context, id string, wanted apigen.ServiceWanted, by string) (out *apigen.Service, err error) {
	err = n.work(ctx, func(w *work) error {
		s, err := w.service(ctx, id)
		if err != nil {
			return err
		}
		if ended(s) && s.Wanted != wanted.String() {
			return ErrServiceEnded
		}
		alone, err := w.unheardService(ctx, s)
		if err != nil {
			return err
		}
		if alone || !ended(s) {
			revision, err := w.changeSwarm(ctx, s.SwarmID)
			if err != nil {
				return err
			}
			n.Log.InfoContext(ctx, "a service is given up", "service", s.ID, "swarm", s.SwarmID, "name", deref(s.Name), "wanted", wanted, "by", by)
			if alone {
				return w.DeleteService(ctx, s.ID)
			}
			if err := w.EndService(ctx, store.EndServiceParams{ID: s.ID, Wanted: wanted.String(), ChangedAt: n.now(), ChangedRevision: revision}); err != nil {
				return err
			}
		}
		view, err := n.serviceView(ctx, w.Queries, s.ID)
		out = &view
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (w *work) unheardService(ctx context.Context, s store.Service) (bool, error) {
	if abandoned, err := w.IsAbandoned(ctx, s.SwarmID); err != nil || abandoned {
		return abandoned, err
	}
	if s.Served {
		return false, nil
	}
	reported, err := w.ListReportedServices(ctx, &s.ID)
	return !slices.ContainsFunc(reported, there), err
}

// there reports whether Swarm has a service that was reported.
func there(r store.ReportedService) bool { return r.State != apigen.ReportedServiceStateGone.String() }
