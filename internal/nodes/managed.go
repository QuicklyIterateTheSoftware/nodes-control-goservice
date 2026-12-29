package nodes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	maxManagedItems = 10000
	maxManagedUsers = 1000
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
		if im.SizeBytes < 0 || im.Containers < 0 {
			return Invalid("managed image %s has a negative number", shortened(im.ID, 64))
		}
		im.ID = shortened(im.ID, 128)
		im.Repository = shortened(im.Repository, 512)
		im.Tag = shortened(im.Tag, 255)
		im.Digest = oneLine(im.Digest, 512)
		im.CreatedAt = moment(im.CreatedAt)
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

func (n *Nodes) takeManaged(ctx context.Context, w *work, node string, m *apigen.ReportedManaged) error {
	if m == nil {
		return w.DeleteNodeManaged(ctx, node)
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
	})
}

// NodeImages lists the platform Docker images last reported on target.
func (n *Nodes) NodeImages(ctx context.Context, target string) (apigen.NodeImageList, error) {
	out := apigen.NodeImageList{Images: []apigen.ManagedImage{}}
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
		return json.Unmarshal(row.Images, &out.Images)
	})
	if out.Images == nil {
		out.Images = []apigen.ManagedImage{}
	}
	return out, err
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
