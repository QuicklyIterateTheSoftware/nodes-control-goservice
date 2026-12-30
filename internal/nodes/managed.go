package nodes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	maxManagedItems = 10000
	maxManagedUsers = 1000
	// managedLooksWithin: an agent looks every minute. When its last look is that much older than its report, the looks fail.
	managedLooksWithin = 20 * time.Minute
	// removedImagesFor is how long the images of a machine count as in use after its node was removed. The machine mostly runs on.
	removedImagesFor = 24 * time.Hour
)

// cleanManaged checks and sanitises what a node's agent reports of the platform objects it manages.
func cleanManaged(m *apigen.ReportedManaged) error {
	if m == nil {
		return nil
	}
	if len(m.Images) > maxManagedItems || len(m.Volumes) > maxManagedItems || len(m.Configs) > maxManagedItems || len(m.Secrets) > maxManagedItems {
		return Invalid("managed inventory has more than %d items", maxManagedItems)
	}
	m.Images = list(m.Images)
	m.Volumes = list(m.Volumes)
	m.Configs = list(m.Configs)
	m.Secrets = list(m.Secrets)

	for i := range m.Images {
		im := &m.Images[i]
		if len(im.Tags) > maxManagedItems || len(im.Digests) > maxManagedItems { // none is left out in silence: the registry would delete it
			return Invalid("managed image %s has more than %d names", shortened(im.ID, 64), maxManagedItems)
		}
		if im.SizeBytes < 0 || im.Containers < 0 {
			return Invalid("managed image %s has a negative number", shortened(im.ID, 64))
		}
		im.ID = shortened(im.ID, 128)
		im.Repository = shortened(im.Repository, 512)
		im.Tag = shortened(im.Tag, 255)
		im.Digest = oneLine(im.Digest, 512)
		im.CreatedAt = moment(im.CreatedAt)
		im.Tags, im.Digests = cleanNames(im.Tags), cleanNames(im.Digests)
	}
	slices.SortFunc(m.Images, func(a, b apigen.ManagedImage) int {
		return cmp.Or(strings.Compare(a.Repository, b.Repository), strings.Compare(a.Tag, b.Tag), strings.Compare(a.ID, b.ID))
	})

	for i := range m.Volumes {
		v := &m.Volumes[i]
		if v.Kind.IsZero() {
			return Invalid("managed volume %s has no kind", shortened(v.Name, 64))
		}
		if v.SizeBytes != nil && *v.SizeBytes < 0 {
			return Invalid("managed volume %s has a negative size", shortened(v.Name, 64))
		}
		v.Name = shortened(v.Name, 255)
		v.Driver = shortened(v.Driver, 128)
		v.Mountpoint = shortened(v.Mountpoint, 4096)
		v.UsedBy = cleanUsers(v.UsedBy)
	}
	slices.SortFunc(m.Volumes, func(a, b apigen.ManagedVolume) int { return strings.Compare(a.Name, b.Name) })

	for i := range m.Configs {
		c := &m.Configs[i]
		c.ID = shortened(c.ID, 128)
		c.Name = shortened(c.Name, 255)
		c.CreatedAt = moment(c.CreatedAt)
		c.UpdatedAt = moment(c.UpdatedAt)
		c.UsedBy = cleanUsers(c.UsedBy)
	}
	slices.SortFunc(m.Configs, func(a, b apigen.ManagedConfig) int { return strings.Compare(a.Name, b.Name) })

	// Secrets carry only their names, deduplicated and sorted.
	seen := map[string]bool{}
	cleanSecrets := make([]apigen.ManagedSecret, 0, len(m.Secrets))
	for _, s := range m.Secrets {
		name := shortened(s.Name, 255)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		cleanSecrets = append(cleanSecrets, apigen.ManagedSecret{Name: name})
	}
	slices.SortFunc(cleanSecrets, func(a, b apigen.ManagedSecret) int { return strings.Compare(a.Name, b.Name) })
	m.Secrets = cleanSecrets
	return nil
}

func cleanNames(in []string) []string {
	out := make([]string, 0, len(in))
	for _, name := range in {
		if name = shortened(name, 512); name != "" {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func cleanUsers(in []string) []string {
	out := make([]string, 0, min(len(in), maxManagedUsers))
	for _, u := range in {
		if len(out) >= maxManagedUsers {
			break
		}
		if s := shortened(u, 255); s != "" {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// looked takes the time of the agent's look out of a report, so that it alone makes no new one of it. A clock that is ahead does not make a look younger than the report.
func (n *Nodes) looked(m *apigen.ReportedManaged) *time.Time {
	if m == nil {
		return nil
	}
	at := moment(m.LookedAt)
	if now := n.now(); at != nil && at.After(now) {
		at = &now
	}
	m.LookedAt = nil
	return at
}

// takeManaged takes the lists of a report. before is when the report before it came.
func (n *Nodes) takeManaged(ctx context.Context, w *work, node string, m *apigen.ReportedManaged, looked, before *time.Time) error {
	if m == nil { // an agent that has not looked yet, or one from before: what the node had, it mostly still has
		if before == nil {
			before = new(n.now())
		}
		return w.SetManagedSilent(ctx, store.SetManagedSilentParams{NodeID: node, Since: *before})
	}
	images, err := json.Marshal(m.Images)
	if err != nil {
		return err
	}
	volumes, err := json.Marshal(m.Volumes)
	if err != nil {
		return err
	}
	configs, err := json.Marshal(m.Configs)
	if err != nil {
		return err
	}
	secrets, err := json.Marshal(m.Secrets)
	if err != nil {
		return err
	}
	return w.PutNodeManaged(ctx, store.PutNodeManagedParams{
		NodeID:     node,
		Images:     images,
		Volumes:    volumes,
		Configs:    configs,
		Secrets:    secrets,
		ReportedAt: n.now(),
		LookedAt:   looked,
	})
}

// NodeImages lists the platform Docker images last reported on target.
func (n *Nodes) NodeImages(ctx context.Context, target string) (apigen.NodeImageList, error) {
	out := apigen.NodeImageList{LookedAt: nil, RemovedAt: nil, Images: []apigen.ManagedImage{}}
	err := n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err != nil {
			return err
		}
		row, err := q.GetNodeImages(ctx, node.ID)
		if err == nil {
			out.LookedAt = &row.LookedAt
			out.Images, err = imagesOf(row.Images)
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if node.Address != nil { // it has not said yet what it has, and what the machine of before had is no answer
			return nil
		}
		removed, err := q.ListRemovedImages(ctx, store.ListRemovedImagesParams{Since: n.now().Add(-removedImagesFor), Node: &node.ID})
		if err != nil || len(removed) == 0 {
			return err
		}
		out.LookedAt, out.RemovedAt = &removed[0].LookedAt, &removed[0].RemovedAt
		out.Images, err = imagesOf(removed[0].Images)
		return err
	})
	return out, err
}

// imagesOf reads a list of images, and gives those of an agent from before, which names one tag and one digest, their full names too.
func imagesOf(raw []byte) ([]apigen.ManagedImage, error) {
	out := []apigen.ManagedImage{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	for i := range out {
		im := &out[i]
		im.Tags, im.Digests = list(im.Tags), list(im.Digests)
		if im.Repository == "" || im.Repository == "<none>" {
			continue
		}
		if len(im.Tags) == 0 && im.Tag != "" && im.Tag != "<none>" {
			im.Tags = []string{im.Repository + ":" + im.Tag}
		}
		if len(im.Digests) == 0 && deref(im.Digest) != "" {
			im.Digests = []string{im.Repository + "@" + *im.Digest}
		}
	}
	return list(out), nil
}

// NodeVolumes lists the platform Docker volumes last reported on target.
func (n *Nodes) NodeVolumes(ctx context.Context, target string) (apigen.NodeVolumeList, error) {
	out := apigen.NodeVolumeList{Volumes: []apigen.ManagedVolume{}}
	err := n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err != nil {
			return err
		}
		row, err := q.GetNodeManaged(ctx, node.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(row.Volumes, &out.Volumes)
	})
	if out.Volumes == nil {
		out.Volumes = []apigen.ManagedVolume{}
	}
	return out, err
}

// NodeConfigs lists the platform Swarm configs last reported on target.
func (n *Nodes) NodeConfigs(ctx context.Context, target string) (apigen.NodeConfigList, error) {
	out := apigen.NodeConfigList{Configs: []apigen.ManagedConfig{}}
	err := n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err != nil {
			return err
		}
		row, err := q.GetNodeManaged(ctx, node.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(row.Configs, &out.Configs)
	})
	if out.Configs == nil {
		out.Configs = []apigen.ManagedConfig{}
	}
	return out, err
}

// NodeSecrets lists the names of the platform secrets on target (never any value).
// Unions reported Swarm secret names on the node, managed container secret names on the node,
// and secret names of platform Swarm services with tasks on the node.
func (n *Nodes) NodeSecrets(ctx context.Context, target string) (apigen.NodeSecretList, error) {
	out := apigen.NodeSecretList{Secrets: []apigen.ManagedSecret{}}
	err := n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err != nil {
			return err
		}
		names := map[string]bool{}

		// 1. Swarm secrets reported by the node's agent (managers).
		if row, err := q.GetNodeManaged(ctx, node.ID); err == nil {
			var reported []apigen.ManagedSecret
			if err := json.Unmarshal(row.Secrets, &reported); err != nil {
				return err
			}
			for _, s := range reported {
				if s.Name != "" {
					names[s.Name] = true
				}
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		// 2. Managed container secret variable names on this node.
		containers, err := q.ListContainersOf(ctx, node.ID)
		if err != nil {
			return err
		}
		for _, c := range containers {
			if c.Wanted == apigen.ContainerWantedEnded.String() {
				continue
			}
			for _, name := range c.SecretNames {
				if name != "" {
					names[name] = true
				}
			}
		}

		// 3. Platform Swarm service secrets for services running tasks on this node (covers workers too).
		agent, err := q.GetDockerAgent(ctx, node.ID)
		if err == nil && agent.SwarmNodeID != nil && *agent.SwarmNodeID != "" {
			swarmNodeID := *agent.SwarmNodeID
			if swarm, err := q.GetSwarmOf(ctx, node.ID); err == nil {
				reportedSvcs, err := q.ListReportedServicesOf(ctx, swarm.ID)
				if err != nil {
					return err
				}
				activeOnNode := map[string]bool{}
				for _, rs := range reportedSvcs {
					var tasks []struct {
						NodeID *string `json:"nodeId"`
					}
					if json.Unmarshal(rs.Tasks, &tasks) == nil {
						for _, tk := range tasks {
							if tk.NodeID != nil && *tk.NodeID == swarmNodeID {
								activeOnNode[rs.ID] = true
								break
							}
						}
					}
				}
				if len(activeOnNode) > 0 {
					svcs, err := q.ListServicesOf(ctx, swarm.ID)
					if err != nil {
						return err
					}
					for _, svc := range svcs {
						if !activeOnNode[svc.ID] || svc.Wanted != apigen.ServiceWantedRunning.String() {
							continue
						}
						for _, name := range svc.SecretNames {
							if name != "" {
								names[name] = true
							}
						}
						if len(svc.Spec) > 0 {
							var def struct {
								SecretFiles []struct {
									Secret string `json:"secret"`
								} `json:"secretFiles"`
							}
							if json.Unmarshal(svc.Spec, &def) == nil {
								for _, sf := range def.SecretFiles {
									if sf.Secret != "" {
										names[sf.Secret] = true
									}
								}
							}
						}
					}
				}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		sorted := make([]string, 0, len(names))
		for name := range names {
			sorted = append(sorted, name)
		}
		slices.Sort(sorted)
		for _, name := range sorted {
			out.Secrets = append(out.Secrets, apigen.ManagedSecret{Name: name})
		}
		return nil
	})
	return out, err
}
