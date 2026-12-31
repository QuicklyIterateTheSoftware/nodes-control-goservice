// Package backupstore reconciles the managed :443 mTLS restic REST backup store container
// on the node configured as the platform's backup host (nodes-168).
package backupstore

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	// Label identifies the managed backup store container and imported image.
	Label = "qits.nodes.backup-store"

	defaultAllowedSAN = "urn:qits:principal:application:qits-orchestrator-goservice"

	lookEvery   = 15 * time.Second
	lookSoon    = 2 * time.Second
	stopTimeout = 10 * time.Second
	memory      = 256 << 20

	notesVersion = 1
	maxNotes     = 1 << 20
)

// Host is what the backup store loop needs from containers.Process.
type Host interface {
	Log() *slog.Logger
	Now() time.Time
	StateDir() string
	Listed() time.Time
	Changed()
	OpenBackupStoreKey(sealed, sealedFor *string) (string, error)
}

// Options configure the backup store loop; zero value is production.
type Options struct {
	Docker     *engine.Client
	Program    func() ([]byte, error)
	Tick       time.Duration
	SrvRoot    string
	Fchown     func(fd, uid, gid int) error
	AllowedSAN string
}

// New constructs a backup store loop for containers.Join.
func New(o Options) func(*containers.Process) containers.BackupStore {
	return func(p *containers.Process) containers.BackupStore { return newLoop(p, o) }
}

type notes struct {
	Version int               `json:"version"`
	Images  map[string]string `json:"images"` // program sha256 -> docker image ID
}

// Loop reconciles the managed backup store container on the backup host.
type Loop struct {
	o      Options
	host   Host
	log    *slog.Logger
	docker *engine.Client
	dir    string
	wake   chan struct{}

	mu     sync.Mutex
	wanted *control.WantedBackupStore
	report *control.ReportedBackupStore

	nextLook time.Time
	notes    *notes
}

func newLoop(h Host, o Options) *Loop {
	if o.Docker == nil {
		o.Docker = &engine.Client{}
	}
	if o.Program == nil {
		o.Program = sync.OnceValues(embeddedProgram)
	}
	o.Tick = cmp.Or(o.Tick, time.Second)
	o.AllowedSAN = cmp.Or(o.AllowedSAN, defaultAllowedSAN)
	return &Loop{
		o:      o,
		host:   h,
		log:    h.Log(),
		docker: o.Docker,
		dir:    filepath.Join(h.StateDir(), "backup-store"),
		wake:   make(chan struct{}, 1),
	}
}

// Run reconciles until ctx is cancelled.
func (l *Loop) Run(ctx context.Context) error {
	tick := time.NewTicker(l.o.Tick)
	defer tick.Stop()
	l.nextLook = time.Time{}
	for {
		if !l.host.Now().Before(l.nextLook) {
			l.look(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-l.wake:
			l.nextLook = time.Time{}
		case <-tick.C:
		}
	}
}

// Take receives the latest wanted list from nodes-control.
func (l *Loop) Take(list *control.WantedList) {
	l.mu.Lock()
	l.wanted = list.BackupStore
	l.mu.Unlock()
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Add attaches the latest backup store status to the containers report.
func (l *Loop) Add(r *control.ContainersReport) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.report != nil {
		cp := *l.report
		r.BackupStore = &cp
	}
}

func (l *Loop) setReport(next *control.ReportedBackupStore) {
	l.mu.Lock()
	changed := !sameReport(l.report, next)
	l.report = next
	l.mu.Unlock()
	if changed {
		l.host.Changed()
	}
}

func sameReport(a, b *control.ReportedBackupStore) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.State != b.State {
		return false
	}
	if (a.Problem == nil) != (b.Problem == nil) {
		return false
	}
	return a.Problem == nil || *a.Problem == *b.Problem
}

func (l *Loop) tlsDir() string { return filepath.Join(l.dir, "tls") }

func (l *Loop) look(ctx context.Context) {
	l.mu.Lock()
	wanted := l.wanted
	l.mu.Unlock()
	l.nextLook = l.host.Now().Add(lookEvery)

	if wanted == nil {
		if err := l.without(ctx); err != nil && ctx.Err() == nil {
			l.log.Warn("backup store cleanup failed", "error", err)
			msg := err.Error()
			l.setReport(&control.ReportedBackupStore{State: control.BackupStoreError, Problem: &msg})
			l.nextLook = l.host.Now().Add(lookSoon)
			return
		}
		l.setReport(nil)
		return
	}

	rep := l.with(ctx, wanted)
	if ctx.Err() != nil {
		return
	}
	l.setReport(rep)
}

func (l *Loop) without(ctx context.Context) error {
	if l.host.Listed().IsZero() {
		return nil
	}
	if _, err := os.Stat(l.dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	all, err := l.docker.Containers(ctx, Label)
	if err != nil {
		return err
	}
	for _, c := range all {
		if err := l.remove(ctx, c); err != nil {
			return err
		}
	}
	// Remove TLS material (including private key), never touching /srv/qits/orchestrator/backup data.
	if err := os.RemoveAll(l.tlsDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (l *Loop) with(ctx context.Context, w *control.WantedBackupStore) *control.ReportedBackupStore {
	errReport := func(err error) *control.ReportedBackupStore {
		msg := err.Error()
		l.log.Warn("backup store reconciliation error", "problem", msg)
		l.nextLook = l.host.Now().Add(lookSoon)
		return &control.ReportedBackupStore{State: control.BackupStoreError, Problem: &msg}
	}

	if w.CertificatePEM == nil || strings.TrimSpace(*w.CertificatePEM) == "" ||
		w.Sealed == nil || w.SealedFor == nil || strings.TrimSpace(w.TrustAnchorsPEM) == "" {
		return &control.ReportedBackupStore{State: control.BackupStorePending}
	}

	keyPEM, err := l.host.OpenBackupStoreKey(w.Sealed, w.SealedFor)
	if err != nil {
		return errReport(fmt.Errorf("cannot unseal backup store key: %w", err))
	}

	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return errReport(err)
	}
	if l.notes == nil {
		n, err := loadNotes(l.dir)
		if err != nil {
			return errReport(err)
		}
		l.notes = n
	}

	// Ensure /srv/qits/orchestrator/backup safely with O_NOFOLLOW.
	srvRoot := cmp.Or(l.o.SrvRoot, containers.DefaultSrvRoot)
	if _, err := containers.EnsureDirectory(srvRoot, w.Path, 3, 3, true, 0, 0, false, false, l.o.Fchown); err != nil {
		return errReport(err)
	}
	hostDataDir := w.Path
	if l.o.SrvRoot != "" {
		hostDataDir = filepath.Join(l.o.SrvRoot, strings.TrimPrefix(w.Path, "/srv/"))
	}

	// Write 0700 TLS dir and 0600 server.crt, server.key, trust-anchors.pem atomically.
	// Changing TLS files alone does NOT change the container key, so the running container hot-reloads them.
	if err := l.syncTLSFiles(*w.CertificatePEM, keyPEM, w.TrustAnchorsPEM); err != nil {
		return errReport(err)
	}

	rawProg, err := l.o.Program()
	if err != nil {
		return errReport(err)
	}
	progHash := hash(rawProg)
	key := hash(fmt.Appendln(nil, progHash, w.BindAddress, w.Path, l.o.AllowedSAN))

	all, err := l.docker.Containers(ctx, Label)
	if err != nil {
		return errReport(err)
	}

	var current *engine.Container
	for i := range all {
		if current == nil && all[i].Labels[Label] == key {
			current = &all[i]
			continue
		}
		// Remove stale backup-store containers before starting the new one (both bind <wg-ip>:443).
		if err := l.remove(ctx, all[i]); err != nil {
			return errReport(err)
		}
	}

	if current == nil {
		imageID, err := l.imageOf(ctx, progHash, rawProg)
		if err != nil {
			return errReport(err)
		}
		spec := l.spec(imageID, key, w.BindAddress, hostDataDir)
		id, _, err := l.docker.Create(ctx, spec)
		if err != nil {
			return errReport(err)
		}
		l.log.Info("created backup store container", "container", id, "listen", net.JoinHostPort(w.BindAddress, "443"), "program", short(progHash))
		current = &engine.Container{ID: id, State: engine.StateCreated}
	}

	if current.State != engine.StateRunning {
		if _, err := l.docker.Start(ctx, current.ID); err != nil {
			return errReport(err)
		}
		l.log.Info("started backup store container", "container", current.ID)
	}

	return &control.ReportedBackupStore{State: control.BackupStoreRunning}
}

func (l *Loop) syncTLSFiles(certPEM, keyPEM, anchorsPEM string) error {
	dir := l.tlsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	files := map[string][]byte{
		"server.crt":        []byte(certPEM),
		"server.key":        []byte(keyPEM),
		"trust-anchors.pem": []byte(anchorsPEM),
	}
	for name, want := range files {
		p := filepath.Join(dir, name)
		if existing, err := statefile.Read(p, 1<<20); err == nil && bytes.Equal(existing, want) {
			continue
		}
		if err := statefile.Write(p, want); err != nil {
			return err
		}
	}
	return nil
}

func (l *Loop) spec(imageID, key, bindIP, hostDataDir string) engine.Spec {
	return engine.Spec{
		Name:       "nodes-backup-store-" + short(key),
		Image:      imageID,
		Entrypoint: []string{"/" + programName},
		Env: []string{
			"BACKUP_STORE_LISTEN=" + net.JoinHostPort(bindIP, "443"),
			"BACKUP_STORE_DATA_DIR=/data",
			"BACKUP_STORE_TLS_DIR=/tls",
			"BACKUP_STORE_ALLOWED_SAN=" + l.o.AllowedSAN,
		},
		Labels:      map[string]string{Label: key},
		NetworkMode: "host",
		Mounts: []engine.Mount{
			{Directory: hostDataDir, Target: "/data", ReadOnly: false},
			{Directory: l.tlsDir(), Target: "/tls", ReadOnly: true},
		},
		Restart:     engine.RestartPolicy{Name: "unless-stopped"},
		CapDrop:     []string{"ALL"},
		CapAdd:      []string{"NET_BIND_SERVICE"},
		SecurityOpt: []string{"no-new-privileges"},
		ReadOnly:    true,
		Memory:      memory,
		MemorySwap:  memory,
		Log:         &engine.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
	}
}

func (l *Loop) imageOf(ctx context.Context, progHash string, raw []byte) (string, error) {
	if id := l.notes.Images[progHash]; id != "" {
		if _, err := l.docker.Image(ctx, id); err == nil {
			return id, nil
		} else if !engine.IsNotFound(err) {
			return "", err
		}
	}
	tarBytes, err := image(raw)
	if err != nil {
		return "", err
	}
	id, err := l.docker.Import(ctx, tarBytes, "LABEL "+Label+"="+progHash)
	if err != nil {
		return "", err
	}
	next := notes{Version: notesVersion, Images: map[string]string{progHash: id}}
	old := l.notes.Images
	if err := l.writeNotes(next); err != nil {
		return "", err
	}
	for h, oldID := range old {
		if h != progHash {
			if err := l.docker.RemoveImage(ctx, oldID); err != nil && !engine.IsNotFound(err) {
				l.log.Warn("old backup store image stays", "image", oldID, "error", err)
			}
		}
	}
	return id, nil
}

func (l *Loop) remove(ctx context.Context, c engine.Container) error {
	l.log.Info("removing backup store container", "container", c.ID)
	if c.State == engine.StateRunning || c.State == engine.StateRestarting || c.State == engine.StatePaused {
		if _, err := l.docker.Stop(ctx, c.ID, stopTimeout); err != nil && !engine.IsNoContainer(err) {
			if ctx.Err() != nil {
				return err
			}
			l.log.Warn("backup store container stop failed before removal", "container", c.ID, "error", err)
		}
	}
	if err := l.docker.Remove(ctx, c.ID, engine.Removal{Force: true}); err != nil && !engine.IsNoContainer(err) {
		return err
	}
	return nil
}

func notesFile(dir string) string { return filepath.Join(dir, "notes.json") }

func loadNotes(dir string) (*notes, error) {
	raw, err := statefile.Read(notesFile(dir), maxNotes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	n := &notes{}
	if err != nil || json.Unmarshal(raw, n) != nil || n.Version != notesVersion {
		n = &notes{Version: notesVersion, Images: map[string]string{}}
	}
	if n.Images == nil {
		n.Images = map[string]string{}
	}
	return n, nil
}

func (l *Loop) writeNotes(next notes) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := statefile.Write(notesFile(l.dir), raw); err != nil {
		return err
	}
	l.notes = &next
	return nil
}
