package server_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/certificate"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

type fakeLeafIssuer struct {
	mu      sync.Mutex
	calls   int
	lastDNS []string
	caCert  *x509.Certificate
	caKey   *ecdsa.PrivateKey
	caPEM   string
	now     func() time.Time
}

func newFakeLeafIssuer(t *testing.T, now func() time.Time) *fakeLeafIssuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             now().Add(-time.Hour),
		NotAfter:              now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeLeafIssuer{
		caCert: cert,
		caKey:  key,
		caPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		now:    now,
	}
}

func (f *fakeLeafIssuer) IssueLeaf(_ context.Context, csrPEM string) (certificate.Leaf, error) {
	block, _ := pem.Decode([]byte(csrPEM))
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return certificate.Leaf{}, err
	}
	if err := csr.CheckSignature(); err != nil {
		return certificate.Leaf{}, err
	}
	f.mu.Lock()
	f.calls++
	seq := f.calls + 10
	f.lastDNS = slices.Clone(csr.DNSNames)
	f.mu.Unlock()

	notAfter := f.now().Add(7 * 24 * time.Hour).UTC().Truncate(time.Second)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(int64(seq)),
		Subject:      pkix.Name{CommonName: csr.DNSNames[0]},
		DNSNames:     csr.DNSNames,
		NotBefore:    f.now().Add(-5 * time.Minute),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, f.caCert, csr.PublicKey, f.caKey)
	if err != nil {
		return certificate.Leaf{}, err
	}
	leafPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return certificate.Leaf{
		Certificate: leafPEM,
		Chain:       leafPEM + f.caPEM,
		Serial:      tmpl.SerialNumber.Text(16),
		NotAfter:    notAfter,
	}, nil
}

func TestBackupStoreAndRestoreTestAPI(t *testing.T) {
	e := testkit.Start(t)
	issuer := newFakeLeafIssuer(t, e.Clock.Now)
	e.Nodes.LeafIssuer = issuer
	e.Nodes.TrustAnchorsPEM = issuer.caPEM
	e.Sync(t, "alpha", "beta", "nodocker")

	alpha := withDocker(t, e, 1, "alpha", 4000)
	beta := withDocker(t, e, 2, "beta", 4000)
	e.Join(t, "nodocker", "nodocker")
	e.Report(t, testkit.ID(1), "alpha", 27812, nil)
	e.Report(t, testkit.ID(2), "beta", 27812, nil)

	// 1. Initial GET /nodes/api/backup is empty.
	var cfg apigen.BackupConfig
	e.Must(t, "qits:agent", "GET", "/nodes/api/backup", nil, &cfg)
	if cfg.BackupHost != nil || len(cfg.RestoreTestNodes) != 0 {
		t.Fatalf("initial backup config = %+v", cfg)
	}
	// Role enforcement: qits:agent cannot write; qits:desk cannot read backup config.
	if st, _, _ := e.Call(t, "qits:agent", "PUT", "/nodes/api/nodes/alpha/backup-store", map[string]any{"enabled": true}); st != 403 {
		t.Fatalf("qits:agent PUT backup-store = %d, want 403", st)
	}
	if st, _, _ := e.Call(t, "qits:agent", "PUT", "/nodes/api/nodes/alpha/restore-test", map[string]any{"enabled": true}); st != 403 {
		t.Fatalf("qits:agent PUT restore-test = %d, want 403", st)
	}
	if st, _, _ := e.Call(t, "qits:desk", "GET", "/nodes/api/backup", nil); st != 403 {
		t.Fatalf("qits:desk GET backup = %d, want 403", st)
	}

	// 2. Node without Docker refused for both backup-store and restore-test.
	e.Refused(t, 409, "no-docker", testkit.Admin, "PUT", "/nodes/api/nodes/nodocker/backup-store", map[string]any{"enabled": true})
	e.Refused(t, 409, "no-docker", testkit.Admin, "PUT", "/nodes/api/nodes/nodocker/restore-test", map[string]any{"enabled": true})

	// 3. Public endpoint refused with public-endpoint-unsupported.
	e.Store.ReleasePublicIngress("2026.1230.150000", true)
	e.Must(t, testkit.Admin, "POST", "/nodes/api/public-endpoints", map[string]any{
		"name":      "edge-1",
		"addresses": []string{"203.0.113.10"},
		"outside":   false,
	}, nil)
	e.Refused(t, 409, "public-endpoint-unsupported", testkit.Admin, "PUT", "/nodes/api/nodes/edge-1/backup-store", map[string]any{"enabled": true})
	e.Refused(t, 409, "public-endpoint-unsupported", testkit.Admin, "PUT", "/nodes/api/nodes/edge-1/restore-test", map[string]any{"enabled": true})

	// 4. Enable backup-store on alpha -> succeeds, refuses beta with 409 backup-host-conflict.
	var node apigen.Node
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/alpha/backup-store", map[string]any{"enabled": true}, &node)
	if !node.Backup.Store || node.Backup.RestoreTest {
		t.Fatalf("alpha backup summary = %+v", node.Backup)
	}
	// Manual allowedPorts on Node DTO is NOT polluted with 443.
	if len(node.AllowedPorts) != 0 {
		t.Fatalf("expected Node.AllowedPorts untouched, got %+v", node.AllowedPorts)
	}
	e.Refused(t, 409, "backup-host-conflict", testkit.Admin, "PUT", "/nodes/api/nodes/beta/backup-store", map[string]any{"enabled": true})

	// Deleting the backup host is refused with 409 is-backup-host.
	e.Refused(t, 409, "is-backup-host", testkit.Admin, "DELETE", "/nodes/api/nodes/alpha/entry?leaveBehind=true", nil)

	// 5. PeerList for alpha automatically opens tcp/443; beta does not.
	getPeers := func(m *machine) (out apigen.PeerList) {
		t.Helper()
		st, _, body := e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, m.headers(t)...)
		if st != 200 {
			t.Fatalf("GET peers for %s = %d: %s", m.name, st, body)
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	alphaPeers := getPeers(alpha)
	betaPeers := getPeers(beta)
	port443 := apigen.AllowedPort{Protocol: apigen.ProtocolTcp, Port: 443}
	if !slices.Contains(alphaPeers.Self.AllowedPorts, port443) {
		t.Fatalf("alpha peer list should automatically allow tcp/443, got %+v", alphaPeers.Self.AllowedPorts)
	}
	if slices.Contains(betaPeers.Self.AllowedPorts, port443) {
		t.Fatalf("beta peer list must not allow tcp/443, got %+v", betaPeers.Self.AllowedPorts)
	}

	// 6. TendBackupStoreCert issues leaf cert for alpha.nodes.example.org and seals private key for alpha.
	if err := e.Nodes.TendBackupStoreCert(t.Context()); err != nil {
		t.Fatal(err)
	}
	if issuer.calls != 1 || !slices.Equal(issuer.lastDNS, []string{"alpha.nodes.example.org"}) {
		t.Fatalf("issuer calls=%d dns=%v", issuer.calls, issuer.lastDNS)
	}

	// Agent fetches WantedList -> receives BackupStore with cert chain, trust anchors, and sealed key.
	wl := alpha.take(t)
	if wl.BackupStore == nil {
		t.Fatal("expected WantedBackupStore for alpha")
	}
	if wl.BackupStore.BindAddress != "100.97.0.1" || wl.BackupStore.Path != "/srv/qits/orchestrator/backup" ||
		wl.BackupStore.CertificatePem == nil || !strings.Contains(*wl.BackupStore.CertificatePem, "BEGIN CERTIFICATE") ||
		wl.BackupStore.TrustAnchorsPem != issuer.caPEM || wl.BackupStore.Sealed == nil || wl.BackupStore.SealedFor == nil {
		t.Fatalf("unexpected WantedBackupStore: %+v", wl.BackupStore)
	}
	// Verify alpha can unseal the private key.
	rawBox, err := base64.StdEncoding.DecodeString(*wl.BackupStore.Sealed)
	if err != nil {
		t.Fatal(err)
	}
	plain, ok := box.OpenAnonymous(nil, rawBox, alpha.public, alpha.private)
	if !ok {
		t.Fatal("alpha could not unseal backup store private key")
	}
	var secret struct {
		PrivateKeyPEM string `json:"privateKeyPem"`
	}
	if err := json.Unmarshal(plain, &secret); err != nil || !strings.Contains(secret.PrivateKeyPEM, "BEGIN PRIVATE KEY") {
		t.Fatalf("unexpected unsealed payload: %s (%v)", plain, err)
	}

	// Beta gets no BackupStore.
	if betaList := beta.take(t); betaList.BackupStore != nil {
		t.Fatalf("beta should not receive BackupStore, got %+v", betaList.BackupStore)
	}

	// 7. Agent reports live running state -> GET /nodes/api/backup shows it.
	alpha.backupStore = map[string]any{"state": "running", "problem": nil}
	alpha.report(t)

	// 8. Enable restore-test on beta (Docker-only, no Swarm!).
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/beta/restore-test", map[string]any{"enabled": true}, &node)
	if !node.Backup.RestoreTest || node.Backup.Store {
		t.Fatalf("beta backup summary = %+v", node.Backup)
	}

	e.Must(t, testkit.Admin, "GET", "/nodes/api/backup", nil, &cfg)
	if cfg.BackupHost == nil ||
		cfg.BackupHost.Target != "alpha" ||
		cfg.BackupHost.URL != "https://alpha.nodes.example.org/" ||
		cfg.BackupHost.Path != "/srv/qits/orchestrator/backup" ||
		cfg.BackupHost.State != apigen.BackupStoreStateRunning ||
		cfg.BackupHost.CertNotAfter == nil ||
		cfg.BackupHost.ReportedAt == nil ||
		cfg.BackupHost.Problem != nil {
		t.Fatalf("unexpected backupHost: %+v", cfg.BackupHost)
	}
	if len(cfg.RestoreTestNodes) != 1 || cfg.RestoreTestNodes[0].Target != "beta" || !cfg.RestoreTestNodes[0].Online || !cfg.RestoreTestNodes[0].DockerReady {
		t.Fatalf("unexpected restoreTestNodes: %+v", cfg.RestoreTestNodes)
	}

	// 9. Auto-renewal: advance clock to within 48h of expiry -> TendBackupStoreCert renews.
	e.Clock.Add(5*24*time.Hour + time.Hour)
	if err := e.Nodes.TendBackupStoreCert(t.Context()); err != nil {
		t.Fatal(err)
	}
	if issuer.calls != 2 {
		t.Fatalf("expected renewal call, got issuer.calls=%d", issuer.calls)
	}

	// 10. Disable backup-store on alpha -> removes tcp/443 from PeerList, clears WantedBackupStore, backupHost becomes null.
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/alpha/backup-store", map[string]any{"enabled": false}, &node)
	if node.Backup.Store {
		t.Fatalf("expected alpha backup.store=false, got %+v", node.Backup)
	}
	alphaPeers = getPeers(alpha)
	if slices.Contains(alphaPeers.Self.AllowedPorts, port443) {
		t.Fatalf("alpha peer list should remove tcp/443 when disabled, got %+v", alphaPeers.Self.AllowedPorts)
	}
	if wl2 := alpha.take(t); wl2.BackupStore != nil {
		t.Fatalf("expected nil WantedBackupStore after disable, got %+v", wl2.BackupStore)
	}
	e.Must(t, testkit.Admin, "GET", "/nodes/api/backup", nil, &cfg)
	if cfg.BackupHost != nil {
		t.Fatalf("expected backupHost=nil after disable, got %+v", cfg.BackupHost)
	}
}

func TestBackupStorePort443ConflictWithSwarmService(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "gateway")
	gw := inTheSwarm(t, e, 1, "gateway", "manager", inSwarm("m1", "manager"))
	// Report an unmanaged public-ingress service publishing TCP port 443 in sw-1.
	gw.swarm.unmanaged = []any{
		map[string]any{
			"name":        "prod-public-ingress",
			"application": "public-ingress",
			"image":       "registry.qits.example.org/qits/public-ingress:1",
			"live": map[string]any{
				"replicas": 1,
				"labels":   map[string]string{},
				"networks": []string{},
				"dns":      []string{},
				"ports": []any{
					map[string]any{"target": 443, "published": 443, "protocol": "tcp", "mode": "host"},
				},
			},
		},
	}
	gw.report(t)

	e.Refused(t, 409, "port-443-in-use", testkit.Admin, "PUT", "/nodes/api/nodes/gateway/backup-store", map[string]any{"enabled": true})
}
