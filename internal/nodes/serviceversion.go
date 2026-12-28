package nodes

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

var errNoVersionBefore = refusal("no-version-before", "no definition of this service was healthy before the present one, or it was put back already")

// versionBefore is the definition that can be put back, nil for none. The rows have the newest first.
func versionBefore(versions []store.ServiceVersion, service string) *store.ServiceVersion {
	for _, v := range versions {
		if v.ServiceID == service {
			return &v
		}
	}
	return nil
}

func viewVersion(v *store.ServiceVersion) (*apigen.ServiceVersion, error) {
	if v == nil {
		return nil, nil
	}
	var d apigen.ServiceDefinition
	err := json.Unmarshal(v.Spec, &d)
	return &apigen.ServiceVersion{Generation: v.Generation, Deployment: d.Deployment, Image: d.Image}, err
}

// keepVersion keeps the present definition when it was a good one, before another takes its place. s is the service as it was.
func (w *work) keepVersion(ctx context.Context, s store.Service) error {
	if s.Spec == nil || !s.SpecHealthy {
		return nil
	}
	if err := w.KeepServiceVersion(ctx, s.ID); err != nil {
		return err
	}
	return w.KeepServiceVersionSecrets(ctx, s.ID)
}

// sameVersion reports whether two definitions only differ in what differs each time: the caller's word, the name of an image with the same content, and
// the volatile values.
func sameVersion(before, now []byte) (bool, error) {
	var specs [2]apigen.ServiceDefinition
	for i, raw := range [][]byte{before, now} {
		d := &specs[i]
		if err := json.Unmarshal(raw, d); err != nil {
			return false, err
		}
		d.Deployment, d.Image = "", ""
		for _, name := range d.Volatile.Environment {
			delete(d.Environment, name)
		}
		for _, name := range d.Volatile.ContainerLabels {
			delete(d.ContainerLabels, name)
		}
	}
	return reflect.DeepEqual(specs[0], specs[1]), nil
}

// versionHealthy says that the present definition of s got healthy with this result: what was kept from before it changes with that.
func (w *work) versionHealthy(ctx context.Context, s store.Service, r store.ServiceResult, kept bool) error {
	if err := w.SetServiceHealthy(ctx, r.ServiceID); err != nil {
		return err
	}
	if r.ReturnsTo != nil { // it is the present one again, and the one that it replaced is not to come back
		return w.DeleteServiceVersion(ctx, store.DeleteServiceVersionParams{ServiceID: r.ServiceID, Generation: *r.ReturnsTo})
	}
	versions, err := w.ListServiceVersions(ctx, &r.ServiceID)
	newest := versionBefore(versions, r.ServiceID)
	if err != nil || newest == nil {
		return err
	}
	same := false
	if kept { // its tasks run on, so it has the same content and secrets
		if same, err = sameVersion(newest.Spec, s.Spec); err != nil {
			return err
		}
	}
	if same { // the one before that stays the one before
		return w.DeleteServiceVersion(ctx, store.DeleteServiceVersionParams{ServiceID: r.ServiceID, Generation: newest.Generation})
	}
	return w.DeleteServiceVersionsBefore(ctx, store.DeleteServiceVersionsBeforeParams{ServiceID: r.ServiceID, Generation: newest.Generation})
}

// RollBackService requests the definition again that was healthy before the present one.
func (n *Nodes) RollBackService(ctx context.Context, id, deployment, by string) (none apigen.Service, _ error) {
	if err := validWord(deployment); err != nil {
		return none, err
	}
	return n.changeService(ctx, id, func(w *work, s store.Service) error {
		present, err := w.GetServiceResult(ctx, store.GetServiceResultParams{ServiceID: s.ID, Generation: s.Generation})
		if err != nil {
			return err
		}
		if present.ReturnsTo != nil && again(s, apigen.ServiceOperationDeploy, deployment) {
			return nil
		}
		if present.Outcome == apigen.ServiceOutcomePending.String() {
			return ErrUpdateRunning
		}
		versions, err := w.ListServiceVersions(ctx, &s.ID)
		if err != nil {
			return err
		}
		to := versionBefore(versions, s.ID)
		if to == nil {
			return errNoVersionBefore
		}
		if err := n.next(ctx, w, &s, apigen.ServiceOperationDeploy, deployment, by); err != nil {
			return err
		}
		if err := w.SetServiceReturns(ctx, store.SetServiceReturnsParams{ServiceID: s.ID, Generation: s.Generation, ReturnsTo: &to.Generation}); err != nil {
			return err
		}
		if err := w.ReturnService(ctx, store.ReturnServiceParams{ID: s.ID, Generation: to.Generation}); err != nil {
			return err
		}
		if err := w.DeleteServiceSecrets(ctx, s.ID); err != nil {
			return err
		}
		if err := w.ReturnServiceSecrets(ctx, store.ReturnServiceSecretsParams{ServiceID: s.ID, Generation: to.Generation}); err != nil {
			return err
		}
		size, err := w.SizeOfService(ctx, s.ID)
		if err != nil {
			return err
		}
		return w.fits(ctx, s, size)
	})
}

// fits refuses a definition that makes those of its swarm too large together.
func (w *work) fits(ctx context.Context, s store.Service, size int64) error {
	others, err := w.SumServices(ctx, store.SumServicesParams{SwarmID: s.SwarmID, Without: s.ID})
	if err == nil && others+size > maxServiceBytes {
		return errServicesFull
	}
	return err
}

// secretsBefore are the Docker secrets that a service would need again after a rollback, nil for none. The version that is before the one before counts too:
// it takes its place when the present definition turns out to be the same version in other words.
func secretsBefore(versions []store.ServiceVersion, service string) (out []string, err error) {
	for _, v := range versions {
		if v.ServiceID != service {
			continue
		}
		var d apigen.ServiceDefinition
		if err := json.Unmarshal(v.Spec, &d); err != nil {
			return nil, err
		}
		for _, f := range d.SecretFiles {
			out = append(out, f.Secret)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
