package nodes

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/certificate"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// BackupStorePath is the host storage directory mounted into the managed backup store container.
	BackupStorePath = "/srv/qits/orchestrator/backup"
	// BackupStorePort is the HTTPS port served exclusively on the backup host's WireGuard IP.
	BackupStorePort int32 = 443

	backupCertRenewBefore = 48 * time.Hour
	maxBackupProblem      = 1000
)

// Backup store refusals.
var (
	ErrBackupHostConflict = refusal("backup-host-conflict", "another node is already the backup store host: disable it first")
	ErrBackupPortInUse    = refusal("port-443-in-use", "port 443 on this node is already in use by another service")
	ErrIsBackupHost       = refusal("is-backup-host", "this node is the configured backup store host: disable backup store first")
)

// LeafIssuer requests signed leaf certificates from qits-certificates-service.
type LeafIssuer interface {
	IssueLeaf(ctx context.Context, csrPEM string) (certificate.Leaf, error)
}

func backupHostDNS(node store.Node, domain string) string {
	host := node.TargetName
	if node.Name != nil && *node.Name != "" {
		host = *node.Name
	}
	return host + "." + Project + "." + domain
}

func backupHostURL(node store.Node, domain string) string {
	return "https://" + backupHostDNS(node, domain) + "/"
}

// Backup returns the configured backup store host (if any) and all restore-test eligible nodes.
func (n *Nodes) Backup(ctx context.Context) (apigen.BackupConfig, error) {
	out := apigen.BackupConfig{
		BackupHost:       nil,
		RestoreTestNodes: []apigen.RestoreTestNode{},
	}
	err := n.read(ctx, func(q *store.Queries) error {
		allNodes, err := q.ListNodes(ctx)
		if err != nil {
			return err
		}
		agents, err := q.ListDockerAgents(ctx)
		if err != nil {
			return err
		}
		byNode := make(map[string]store.DockerAgent, len(agents))
		for _, a := range agents {
			byNode[a.NodeID] = a
		}
		bs, err := q.GetBackupStore(ctx)
		hasBS := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		now := n.now()
		for _, node := range allNodes {
			if hasBS && node.ID == bs.NodeID {
				state, err := apigen.ParseBackupStoreState(bs.State)
				if err != nil {
					return err
				}
				out.BackupHost = &apigen.BackupHost{
					NodeID:       node.ID,
					Target:       node.TargetName,
					URL:          backupHostURL(node, n.Domain),
					Path:         BackupStorePath,
					State:        state,
					CertNotAfter: bs.CertNotAfter,
					Problem:      bs.Problem,
					ReportedAt:   bs.ReportedAt,
				}
			}
			if node.RestoreTest && !isPublicEndpoint(node) {
				agent, hasAgent := byNode[node.ID]
				online := node.Address != nil && (fresh(node.LastContactAt, now) || (hasAgent && fresh(agent.LastCallAt, now)))
				dockerReady := hasAgent && agent.DockerVersion != nil && saysNow(agent, now) && healthOf(agent.Health, agent.HealthSince) == nil
				out.RestoreTestNodes = append(out.RestoreTestNodes, apigen.RestoreTestNode{
					NodeID:      node.ID,
					Target:      node.TargetName,
					Online:      online,
					DockerReady: dockerReady,
				})
			}
		}
		return nil
	})
	return out, err
}

// PutBackupStore enables or disables a node as the single managed :443 backup store host.
func (n *Nodes) PutBackupStore(ctx context.Context, target string, enabled bool, by string) (out apigen.Node, err error) {
	err = n.write(ctx, func(t *tx) error {
		node, err := find(ctx, t.Queries, target)
		if err != nil {
			return err
		}
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		if err := t.lockWorkload(ctx); err != nil {
			return err
		}
		current, err := t.GetBackupStore(ctx)
		hasCurrent := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if enabled {
			if hasCurrent && current.NodeID == node.ID {
				out, err = n.viewOf(ctx, t.Queries, node.ID)
				return err
			}
			if hasCurrent {
				other, otherErr := t.GetNode(ctx, current.NodeID)
				if otherErr == nil {
					return refusal("backup-host-conflict", "another node (%s) is already the backup store host: disable it first", other.TargetName)
				}
				return ErrBackupHostConflict
			}
			agent, err := t.GetDockerAgent(ctx, node.ID)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.DockerVersion == nil) {
				return refusal("no-docker", "%s has no Docker that answers", node.TargetName)
			}
			if err != nil {
				return err
			}
			if conflict, err := port443Conflict(ctx, t.Queries, node, agent); err != nil {
				return err
			} else if conflict != "" {
				return refusal("port-443-in-use", "port 443 on %s is already in use by %s", node.TargetName, conflict)
			}
			if err := t.SetBackupStore(ctx, store.SetBackupStoreParams{
				NodeID:       node.ID,
				ConfiguredAt: n.now(),
				ConfiguredBy: by,
			}); err != nil {
				return err
			}
			if _, err := t.change(ctx); err != nil {
				return err
			}
			rev, err := t.BumpWorkload(ctx)
			if err != nil {
				return err
			}
			if err := t.SetWantedRevision(ctx, store.SetWantedRevisionParams{NodeID: node.ID, WantedRevision: rev}); err != nil {
				return err
			}
			t.workload = true
			if err := t.tell(ctx, changeSettings, node.ID); err != nil {
				return err
			}
			n.Log.InfoContext(ctx, "a node is configured as the backup store host", "node", node.ID, "target", node.TargetName, "by", by)
		} else if hasCurrent && current.NodeID == node.ID {
			if _, err := t.DeleteBackupStore(ctx, node.ID); err != nil {
				return err
			}
			if _, err := t.change(ctx); err != nil {
				return err
			}
			rev, err := t.BumpWorkload(ctx)
			if err != nil {
				return err
			}
			if err := t.SetWantedRevision(ctx, store.SetWantedRevisionParams{NodeID: node.ID, WantedRevision: rev}); err != nil {
				return err
			}
			t.workload = true
			if err := t.tell(ctx, changeSettings, node.ID); err != nil {
				return err
			}
			n.Log.InfoContext(ctx, "a node is no longer the backup store host", "node", node.ID, "target", node.TargetName, "by", by)
		}
		out, err = n.viewOf(ctx, t.Queries, node.ID)
		return err
	})
	return out, err
}

// PutRestoreTest enables or disables restore-test eligibility on an ordinary Docker node (Swarm not required).
func (n *Nodes) PutRestoreTest(ctx context.Context, target string, enabled bool, by string) (apigen.Node, error) {
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		if enabled {
			agent, err := t.GetDockerAgent(ctx, node.ID)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.DockerVersion == nil) {
				return refusal("no-docker", "%s has no Docker that answers", node.TargetName)
			}
			if err != nil {
				return err
			}
		}
		if node.RestoreTest == enabled {
			return nil
		}
		if err := t.SetNodeRestoreTest(ctx, store.SetNodeRestoreTestParams{ID: node.ID, RestoreTest: enabled}); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "restore-test eligibility of a node is updated", "node", node.ID, "target", node.TargetName, "enabled", enabled, "by", by)
		return t.tell(ctx, changeSettings, node.ID)
	})
}

// port443Conflict reports the name of a swarm service publishing TCP port 443 on node (e.g. public-ingress), or "".
func port443Conflict(ctx context.Context, q *store.Queries, node store.Node, agent store.DockerAgent) (string, error) {
	sw, err := q.GetSwarmOf(ctx, node.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	services, err := q.ListServicesOf(ctx, sw.ID)
	if err != nil {
		return "", err
	}
	for _, s := range services {
		if s.Wanted != apigen.ServiceWantedRunning.String() {
			continue
		}
		def, err := definitionOf(s)
		if err != nil {
			return "", err
		}
		if def == nil {
			continue
		}
		svcName := deref(s.Name)
		for _, p := range def.Ports {
			if p.Published == nil || *p.Published != BackupStorePort || (!p.Protocol.IsZero() && p.Protocol != apigen.ServiceProtocolTcp) {
				continue
			}
			if p.Mode.IsZero() || p.Mode == apigen.ServicePublishModeIngress || s.AskedNode == "" || s.AskedNode == node.ID || isPublicIngressName(svcName, s.Application) {
				if svcName == "" {
					svcName = s.ID
				}
				return svcName, nil
			}
		}
	}
	reported, err := q.ListReportedServices(ctx, nil)
	if err != nil {
		return "", err
	}
	for _, r := range reported {
		if r.SwarmID != sw.ID || r.State == apigen.ServiceStateGone.String() {
			continue
		}
		live, err := viewLive(r.Live)
		if err != nil {
			return "", err
		}
		if live == nil {
			continue
		}
		for _, p := range live.Ports {
			if p.Published == nil || *p.Published != BackupStorePort || p.Protocol != apigen.ServiceProtocolTcp {
				continue
			}
			if p.Mode == apigen.ServicePublishModeIngress || isPublicIngressName(r.Name, nil) || taskRunsOnNode(r.Tasks, agent.SwarmNodeID) {
				return r.Name, nil
			}
		}
	}
	unmanaged, err := q.ListUnmanagedServices(ctx, &sw.ID)
	if err != nil {
		return "", err
	}
	for _, u := range unmanaged {
		live, err := viewLive(u.Live)
		if err != nil {
			return "", err
		}
		if live == nil {
			continue
		}
		for _, p := range live.Ports {
			if p.Published == nil || *p.Published != BackupStorePort || p.Protocol != apigen.ServiceProtocolTcp {
				continue
			}
			return u.Name, nil
		}
	}
	return "", nil
}

func isPublicIngressName(name string, app *string) bool {
	if strings.Contains(name, "public-ingress") {
		return true
	}
	return app != nil && strings.Contains(*app, "public-ingress")
}

func taskRunsOnNode(tasksRaw []byte, swarmNodeID *string) bool {
	if swarmNodeID == nil || len(tasksRaw) == 0 {
		return false
	}
	var tasks []struct {
		NodeID *string `json:"nodeId"`
		State  string  `json:"state"`
	}
	if json.Unmarshal(tasksRaw, &tasks) != nil {
		return false
	}
	for _, t := range tasks {
		if t.NodeID != nil && *t.NodeID == *swarmNodeID && t.State == "running" {
			return true
		}
	}
	return false
}

// wantedBackupStore returns the WantedBackupStore for node if it is the configured backup host, else nil.
func (n *Nodes) wantedBackupStore(ctx context.Context, q *store.Queries, nodeID string) (*apigen.WantedBackupStore, error) {
	bs, err := q.GetBackupStore(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil || bs.NodeID != nodeID {
		return nil, err
	}
	node, err := q.GetNode(ctx, nodeID)
	if err != nil || node.Address == nil {
		return nil, err
	}
	certPEM := bs.LeafChainPem
	if certPEM == nil {
		certPEM = bs.LeafCertPem
	}
	out := &apigen.WantedBackupStore{
		BindAddress:     node.Address.String(),
		Path:            BackupStorePath,
		CertificatePem:  certPEM,
		TrustAnchorsPem: n.TrustAnchorsPEM,
		Sealed:          nil,
		SealedFor:       bs.SealedFor,
	}
	if len(bs.SealedKey) > 0 {
		encoded := base64.StdEncoding.EncodeToString(bs.SealedKey)
		out.Sealed = &encoded
	}
	return out, nil
}

func cleanBackupStore(r *apigen.ReportedBackupStore) error {
	if r == nil {
		return nil
	}
	if r.State.IsZero() {
		return Invalid("backupStore lacks its state")
	}
	r.Problem = oneLine(r.Problem, maxBackupProblem)
	return nil
}

func (n *Nodes) takeBackupStore(ctx context.Context, w *work, nodeID string, r *apigen.ReportedBackupStore) error {
	if r == nil {
		return nil
	}
	bs, err := w.GetBackupStore(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || bs.NodeID != nodeID {
		return err
	}
	now := n.now()
	return w.SetBackupStoreReport(ctx, store.SetBackupStoreReportParams{
		NodeID:     nodeID,
		State:      r.State.String(),
		Problem:    r.Problem,
		ReportedAt: &now,
	})
}

// KeepBackupStoreCert issues and renews the backup host's leaf certificate until ctx ends.
func (n *Nodes) KeepBackupStoreCert(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if err := n.TendBackupStoreCert(ctx); err != nil && ctx.Err() == nil {
			n.Log.WarnContext(ctx, "the backup store certificate cannot be issued or renewed now", "error", err)
		}
	}
}

// TendBackupStoreCert ensures the configured backup store host holds a valid, sealed leaf certificate for <node>.nodes.<domain>.
func (n *Nodes) TendBackupStoreCert(ctx context.Context) error {
	if n.LeafIssuer == nil {
		return nil
	}
	var (
		hasBS bool
		bs    store.BackupStore
		node  store.Node
		agent store.DockerAgent
	)
	err := n.read(ctx, func(q *store.Queries) error {
		var err error
		bs, err = q.GetBackupStore(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		hasBS = true
		if node, err = q.GetNode(ctx, bs.NodeID); err != nil {
			return err
		}
		agent, err = q.GetDockerAgent(ctx, bs.NodeID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil || !hasBS || node.Address == nil {
		return err
	}
	key := deref(agent.SealingKey)
	if key == "" {
		return nil
	}
	dnsName := backupHostDNS(node, n.Domain)
	now := n.now()
	needs := bs.LeafCertPem == nil ||
		len(bs.SealedKey) == 0 ||
		deref(bs.SealedFor) != key ||
		bs.CertNotAfter == nil ||
		!bs.CertNotAfter.After(now.Add(backupCertRenewBefore)) ||
		!certCoversDNS(*bs.LeafCertPem, dnsName)
	if !needs {
		return nil
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), n.Random)
	if err != nil {
		return err
	}
	csrDER, err := x509.CreateCertificateRequest(n.Random, &x509.CertificateRequest{
		DNSNames: []string{dnsName},
	}, priv)
	if err != nil {
		return err
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	leaf, err := n.LeafIssuer.IssueLeaf(ctx, string(csrPEM))
	if err != nil {
		return err
	}
	sealedKey, err := closeFor(n.Random, key, map[string]string{"privateKeyPem": string(keyPEM)})
	if err != nil {
		return err
	}
	return n.work(ctx, func(w *work) error {
		cur, err := w.GetBackupStore(ctx)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && cur.NodeID != node.ID) {
			return nil
		}
		if err != nil {
			return err
		}
		curAgent, err := w.GetDockerAgent(ctx, node.ID)
		if err != nil || deref(curAgent.SealingKey) != key {
			return err
		}
		if err := w.SetBackupStoreCert(ctx, store.SetBackupStoreCertParams{
			NodeID:       node.ID,
			LeafCertPem:  &leaf.Certificate,
			LeafChainPem: &leaf.Chain,
			LeafSerial:   &leaf.Serial,
			CertNotAfter: &leaf.NotAfter,
			SealedKey:    sealedKey.box,
			SealedFor:    sealedKey.key,
		}); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "backup store leaf certificate issued", "node", node.ID, "target", node.TargetName, "dns", dnsName, "serial", leaf.Serial, "notAfter", leaf.NotAfter)
		_, err = w.change(ctx, node.ID)
		return err
	})
}

func certCoversDNS(certPEM, dnsName string) bool {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	return slices.Contains(cert.DNSNames, strings.ToLower(dnsName))
}

func withBackupPort(ports []apigen.AllowedPort, isBackupHost bool) []apigen.AllowedPort {
	if !isBackupHost {
		return ports
	}
	want := apigen.AllowedPort{Protocol: apigen.ProtocolTcp, Port: BackupStorePort}
	if slices.Contains(ports, want) {
		return ports
	}
	return append(ports, want)
}
