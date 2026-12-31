package backupstore

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

type fakeHost struct {
	stateDir string
	log      *slog.Logger
	now      time.Time
	listed   time.Time
	pub, pri [32]byte

	mu      sync.Mutex
	changes int
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeHost{
		stateDir: t.TempDir(),
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		now:      time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC),
		listed:   time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC),
		pub:      [32]byte(key.PublicKey().Bytes()),
		pri:      [32]byte(key.Bytes()),
	}
}

func (h *fakeHost) Log() *slog.Logger { return h.log }
func (h *fakeHost) Now() time.Time    { return h.now }
func (h *fakeHost) StateDir() string  { return h.stateDir }
func (h *fakeHost) Listed() time.Time { return h.listed }
func (h *fakeHost) Changed() {
	h.mu.Lock()
	h.changes++
	h.mu.Unlock()
}

func (h *fakeHost) sealKey(t *testing.T, keyPEM string) (sealed, sealedFor string) {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"privateKeyPem": keyPEM})
	if err != nil {
		t.Fatal(err)
	}
	closed, err := box.SealAnonymous(nil, raw, &h.pub, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(closed), base64.StdEncoding.EncodeToString(h.pub[:])
}

func (h *fakeHost) OpenBackupStoreKey(sealed, sealedFor *string) (string, error) {
	if sealed == nil || sealedFor == nil {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(*sealed)
	if err != nil {
		return "", err
	}
	open, ok := box.OpenAnonymous(nil, raw, &h.pub, &h.pri)
	if !ok {
		return "", os.ErrInvalid
	}
	var content struct {
		PrivateKeyPEM string `json:"privateKeyPem"`
	}
	if err := json.Unmarshal(open, &content); err != nil {
		return "", err
	}
	return content.PrivateKeyPEM, nil
}

func TestReconcileLifecycleAndPreservesDataOnDisable(t *testing.T) {
	ctx := context.Background()
	d := enginetest.New(t)
	h := newFakeHost(t)
	srvRoot := t.TempDir()

	loop := newLoop(h, Options{
		Docker:  engine.New(d.Socket),
		Program: func() ([]byte, error) { return []byte("\x7fELFfake-backup-store-v1"), nil },
		SrvRoot: srvRoot,
		Fchown:  func(_, _, _ int) error { return nil },
	})

	// 1. Pending until certificate and sealed key arrive.
	loop.Take(&control.WantedList{
		BackupStore: &control.WantedBackupStore{
			BindAddress:     "100.97.0.2",
			Path:            "/srv/qits/orchestrator/backup",
			TrustAnchorsPEM: "CA-PEM",
		},
	})
	loop.look(ctx)
	var rep control.ContainersReport
	loop.Add(&rep)
	if rep.BackupStore == nil || rep.BackupStore.State != control.BackupStorePending {
		t.Fatalf("expected pending report, got %+v", rep.BackupStore)
	}

	// 2. Deliver cert + sealed key -> creates dir, TLS files, imports image, runs hardened host-network container.
	cert1 := "CERT-PEM-1"
	sealed1, sealedFor := h.sealKey(t, "KEY-PEM-1")
	loop.Take(&control.WantedList{
		BackupStore: &control.WantedBackupStore{
			BindAddress:     "100.97.0.2",
			Path:            "/srv/qits/orchestrator/backup",
			CertificatePEM:  &cert1,
			TrustAnchorsPEM: "CA-PEM",
			Sealed:          &sealed1,
			SealedFor:       &sealedFor,
		},
	})
	loop.look(ctx)

	rep = control.ContainersReport{}
	loop.Add(&rep)
	if rep.BackupStore == nil || rep.BackupStore.State != control.BackupStoreRunning || rep.BackupStore.Problem != nil {
		t.Fatalf("expected running report, got %+v", rep.BackupStore)
	}

	// Verify data dir created and write a sentinel file to prove disabling never deletes backup data.
	dataDir := filepath.Join(srvRoot, "qits", "orchestrator", "backup")
	if err := os.WriteFile(filepath.Join(dataDir, "config"), []byte("restic-config"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify TLS dir permissions (0700) and file permissions (0600).
	tlsInfo, err := os.Stat(loop.tlsDir())
	if err != nil || tlsInfo.Mode().Perm() != 0o700 {
		t.Fatalf("tlsDir mode = %v err=%v, want 0700", tlsInfo, err)
	}
	for name, want := range map[string]string{
		"server.crt":        "CERT-PEM-1",
		"server.key":        "KEY-PEM-1",
		"trust-anchors.pem": "CA-PEM",
	} {
		p := filepath.Join(loop.tlsDir(), name)
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v err=%v, want 0600", name, st, err)
		}
		got, err := os.ReadFile(p)
		if err != nil || string(got) != want {
			t.Fatalf("%s content = %q err=%v, want %q", name, got, err, want)
		}
	}

	// Verify container spec in fake Docker daemon.
	containersList, err := engine.New(d.Socket).Containers(ctx, Label)
	if err != nil || len(containersList) != 1 {
		t.Fatalf("expected 1 backup store container, got %+v err=%v", containersList, err)
	}
	firstID := containersList[0].ID
	dc, ok := d.Container(firstID)
	if !ok {
		t.Fatalf("container %s missing from fake docker", firstID)
	}
	hc := dc.Config.HostConfig
	if hc.NetworkMode != "host" ||
		!hc.ReadonlyRootfs ||
		hc.Memory != 256<<20 ||
		!slices.Equal(hc.CapDrop, []string{"ALL"}) ||
		!slices.Equal(hc.CapAdd, []string{"NET_BIND_SERVICE"}) ||
		!slices.Equal(hc.SecurityOpt, []string{"no-new-privileges"}) ||
		hc.RestartPolicy.Name != "unless-stopped" {
		t.Fatalf("unexpected container hardening: %+v", hc)
	}
	if !slices.Contains(dc.Config.Env, "BACKUP_STORE_LISTEN=100.97.0.2:443") {
		t.Fatalf("expected listen on WG IP 100.97.0.2:443, got env %v", dc.Config.Env)
	}

	// 3. Rotate TLS cert+key -> updates files in place WITHOUT recreating container.
	cert2 := "CERT-PEM-2"
	sealed2, _ := h.sealKey(t, "KEY-PEM-2")
	loop.Take(&control.WantedList{
		BackupStore: &control.WantedBackupStore{
			BindAddress:     "100.97.0.2",
			Path:            "/srv/qits/orchestrator/backup",
			CertificatePEM:  &cert2,
			TrustAnchorsPEM: "CA-PEM",
			Sealed:          &sealed2,
			SealedFor:       &sealedFor,
		},
	})
	loop.look(ctx)
	containersList, _ = engine.New(d.Socket).Containers(ctx, Label)
	if len(containersList) != 1 || containersList[0].ID != firstID {
		t.Fatalf("expected cert rotation to keep container %s, got %+v", firstID, containersList)
	}
	if got, _ := os.ReadFile(filepath.Join(loop.tlsDir(), "server.crt")); string(got) != "CERT-PEM-2" {
		t.Fatalf("server.crt not updated: %q", got)
	}

	// 4. Disable backup store -> removes container + TLS files, preserves /srv/qits/orchestrator/backup data!
	loop.Take(&control.WantedList{BackupStore: nil})
	loop.look(ctx)
	containersList, _ = engine.New(d.Socket).Containers(ctx, Label)
	if len(containersList) != 0 {
		t.Fatalf("expected container removed on disable, got %+v", containersList)
	}
	if _, err := os.Stat(loop.tlsDir()); !os.IsNotExist(err) {
		t.Fatalf("expected TLS dir removed on disable, err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dataDir, "config")); err != nil || !strings.Contains(string(got), "restic-config") {
		t.Fatalf("backup data must be preserved on disable! got=%q err=%v", got, err)
	}
	rep = control.ContainersReport{}
	loop.Add(&rep)
	if rep.BackupStore != nil {
		t.Fatalf("expected nil report when disabled, got %+v", rep.BackupStore)
	}
}
