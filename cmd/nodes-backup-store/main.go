// Command nodes-backup-store serves a restic REST API v2 repository over HTTPS with
// mutual TLS restricted strictly to the platform orchestrator workload principal.
// It is embedded in nodes-agent and run as a managed container on the backup store host (nodes-168).
package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultListen     = "127.0.0.1:443"
	defaultDataDir    = "/data"
	defaultTLSDir     = "/tls"
	defaultAllowedSAN = "urn:qits:principal:application:qits-orchestrator-goservice"

	resticMediaV1 = "application/vnd.x.restic.rest.v1"
	resticMediaV2 = "application/vnd.x.restic.rest.v2"

	maxTLSFile = 1 << 20
)

var validTypes = map[string]bool{
	"data":      true,
	"keys":      true,
	"locks":     true,
	"snapshots": true,
	"index":     true,
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fsFlags := flag.NewFlagSet("nodes-backup-store", flag.ContinueOnError)
	listen := fsFlags.String("listen", envOr("BACKUP_STORE_LISTEN", defaultListen), "address to listen on (ip:port)")
	dataDir := fsFlags.String("data-dir", envOr("BACKUP_STORE_DATA_DIR", defaultDataDir), "restic repository root directory")
	tlsDir := fsFlags.String("tls-dir", envOr("BACKUP_STORE_TLS_DIR", defaultTLSDir), "directory holding server.crt, server.key, and trust-anchors.pem")
	allowedSAN := fsFlags.String("allowed-san", envOr("BACKUP_STORE_ALLOWED_SAN", defaultAllowedSAN), "exact client certificate URI SAN allowed to connect")
	if err := fsFlags.Parse(args); err != nil {
		return 2
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if strings.TrimSpace(*allowedSAN) == "" {
		log.Error("allowed-san must not be empty")
		return 2
	}
	reloader := newTLSReloader(*tlsDir, *allowedSAN, log)
	if _, err := reloader.config(); err != nil {
		log.Error("cannot load initial TLS material", "tlsDir", *tlsDir, "error", err)
		return 1
	}
	store, err := newStore(*dataDir, *allowedSAN, log)
	if err != nil {
		log.Error("cannot open data directory", "dataDir", *dataDir, "error", err)
		return 1
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Error("cannot listen", "listen", *listen, "error", err)
		return 1
	}
	tlsLn := tls.NewListener(ln, &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return reloader.config()
		},
	})
	srv := &http.Server{
		Handler:           store,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Info("nodes-backup-store listening", "addr", ln.Addr().String(), "dataDir", *dataDir, "allowedSAN", *allowedSAN)
	if err := srv.Serve(tlsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server stopped with error", "error", err)
		return 1
	}
	return 0
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// tlsReloader hot-reloads server.crt, server.key, and trust-anchors.pem on file changes
// without dropping active TLS connections.
type tlsReloader struct {
	dir        string
	allowedSAN string
	log        *slog.Logger

	mu     sync.RWMutex
	stamp  tlsStamp
	cached *tls.Config
}

type fileStamp struct {
	modTime int64
	size    int64
}

type tlsStamp struct {
	cert    fileStamp
	key     fileStamp
	anchors fileStamp
}

func newTLSReloader(dir, allowedSAN string, log *slog.Logger) *tlsReloader {
	return &tlsReloader{dir: dir, allowedSAN: allowedSAN, log: log}
}

func (r *tlsReloader) paths() (certPath, keyPath, anchorsPath string) {
	return filepath.Join(r.dir, "server.crt"),
		filepath.Join(r.dir, "server.key"),
		filepath.Join(r.dir, "trust-anchors.pem")
}

func statFile(path string) (fileStamp, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return fileStamp{}, err
	}
	if !st.Mode().IsRegular() {
		return fileStamp{}, fmt.Errorf("%s is not a regular file", path)
	}
	return fileStamp{modTime: st.ModTime().UnixNano(), size: st.Size()}, nil
}

func readRegularNoFollow(path string, maxBytes int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if st.Size() > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, maxBytes)
	}
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func (r *tlsReloader) currentStamp() (tlsStamp, error) {
	cp, kp, ap := r.paths()
	cs, err := statFile(cp)
	if err != nil {
		return tlsStamp{}, err
	}
	ks, err := statFile(kp)
	if err != nil {
		return tlsStamp{}, err
	}
	as, err := statFile(ap)
	if err != nil {
		return tlsStamp{}, err
	}
	return tlsStamp{cert: cs, key: ks, anchors: as}, nil
}

func (r *tlsReloader) config() (*tls.Config, error) {
	st, err := r.currentStamp()
	if err == nil {
		r.mu.RLock()
		if r.cached != nil && r.stamp == st {
			cfg := r.cached
			r.mu.RUnlock()
			return cfg, nil
		}
		r.mu.RUnlock()
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	st, err = r.currentStamp()
	if err != nil {
		if r.cached != nil {
			r.log.Warn("TLS material stat failed; keeping previous configuration", "error", err)
			return r.cached, nil
		}
		return nil, err
	}
	if r.cached != nil && r.stamp == st {
		return r.cached, nil
	}
	cfg, err := r.loadLocked()
	if err != nil {
		if r.cached != nil {
			r.log.Warn("TLS material reload failed; keeping previous configuration", "error", err)
			return r.cached, nil
		}
		return nil, err
	}
	r.cached = cfg
	r.stamp = st
	return cfg, nil
}

func (r *tlsReloader) loadLocked() (*tls.Config, error) {
	cp, kp, ap := r.paths()
	certPEM, err := readRegularNoFollow(cp, maxTLSFile)
	if err != nil {
		return nil, fmt.Errorf("read server cert: %w", err)
	}
	keyPEM, err := readRegularNoFollow(kp, maxTLSFile)
	if err != nil {
		return nil, fmt.Errorf("read server key: %w", err)
	}
	anchorsPEM, err := readRegularNoFollow(ap, maxTLSFile)
	if err != nil {
		return nil, fmt.Errorf("read trust anchors: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse server key pair: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(anchorsPEM) {
		return nil, errors.New("trust-anchors.pem contains no valid certificates")
	}
	allowed := r.allowedSAN
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.VerifiedChains) == 0 || len(cs.VerifiedChains[0]) == 0 {
				return errors.New("client certificate not verified")
			}
			if !hasAllowedURISAN(cs.VerifiedChains[0][0], allowed) {
				return errors.New("client certificate URI SAN not authorized")
			}
			return nil
		},
	}, nil
}

func hasAllowedURISAN(cert *x509.Certificate, want string) bool {
	if cert == nil || want == "" {
		return false
	}
	for _, u := range cert.URIs {
		if u.String() == want {
			return true
		}
	}
	return false
}

// resticStore implements restic REST API v2 backed by a local directory with O_NOFOLLOW safety.
type resticStore struct {
	dataDir    string
	allowedSAN string
	log        *slog.Logger
}

func newStore(dataDir, allowedSAN string, log *slog.Logger) (*resticStore, error) {
	info, err := os.Lstat(dataDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dataDir)
	}
	return &resticStore{dataDir: dataDir, allowedSAN: allowedSAN, log: log}, nil
}

func (s *resticStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 || !hasAllowedURISAN(r.TLS.VerifiedChains[0][0], s.allowedSAN) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	rawPath := r.URL.EscapedPath()
	if strings.Contains(rawPath, "..") || strings.Contains(rawPath, "//") || strings.Contains(rawPath, "\\") || strings.ContainsAny(rawPath, "\x00%") {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	p := r.URL.Path
	if p == "/" {
		s.handleRoot(w, r)
		return
	}
	if p == "/config" {
		s.handleConfig(w, r)
		return
	}

	trimmed := strings.TrimPrefix(p, "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || !validTypes[parts[0]] {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	kind, name := parts[0], parts[1]
	if name == "" {
		s.handleList(w, r, kind)
		return
	}
	if !isHex64(name) {
		http.Error(w, "invalid object id", http.StatusBadRequest)
		return
	}
	s.handleObject(w, r, kind, name)
}

func (s *resticStore) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Query().Get("create") != "true" {
		http.Error(w, "create=true required", http.StatusBadRequest)
		return
	}
	for kind := range validTypes {
		if err := ensureSubdir(s.dataDir, kind); err != nil {
			s.log.Error("init subdir failed", "dir", kind, "error", err)
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}
	}
	dataRoot := filepath.Join(s.dataDir, "data")
	for i := range 256 {
		if err := ensureSubdir(dataRoot, fmt.Sprintf("%02x", i)); err != nil {
			s.log.Error("init data bucket failed", "bucket", i, "error", err)
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (s *resticStore) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		s.serveFile(w, r, s.dataDir, "config")
	case http.MethodPost:
		if exists, err := regularExists(s.dataDir, "config"); err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		} else if exists {
			http.Error(w, "config already exists", http.StatusForbidden)
			return
		}
		s.writeAtomic(w, r, s.dataDir, "config")
	case http.MethodDelete:
		s.deleteFile(w, s.dataDir, "config")
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

type listEntry struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

func (s *resticStore) handleList(w http.ResponseWriter, r *http.Request, kind string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	entries := []listEntry{}
	dir, err := openDirNoFollow(s.dataDir, kind)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.writeListResponse(w, r, entries)
			return
		}
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	defer dir.Close()

	if kind == "data" {
		if err := listDataDir(dir, &entries); err != nil {
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}
	} else {
		if err := listFlatDir(dir, &entries); err != nil {
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}
	}
	slices.SortFunc(entries, func(a, b listEntry) int {
		return strings.Compare(a.Name, b.Name)
	})
	s.writeListResponse(w, r, entries)
}

func (s *resticStore) writeListResponse(w http.ResponseWriter, r *http.Request, entries []listEntry) {
	accept := r.Header.Get("Accept")
	if strings.Contains(accept, resticMediaV1) && !strings.Contains(accept, resticMediaV2) {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name
		}
		w.Header().Set("Content-Type", resticMediaV1)
		_ = json.NewEncoder(w).Encode(names)
		return
	}
	w.Header().Set("Content-Type", resticMediaV2)
	_ = json.NewEncoder(w).Encode(entries)
}

func listFlatDir(dir *os.Root, out *[]listEntry) error {
	f, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	des, err := f.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, de := range des {
		name := de.Name()
		if !isHex64(name) {
			continue
		}
		st, err := dir.Lstat(name)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		*out = append(*out, listEntry{Name: name, Size: st.Size()})
	}
	return nil
}

func listDataDir(dir *os.Root, out *[]listEntry) error {
	f, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	des, err := f.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, de := range des {
		name := de.Name()
		if isHex2(name) {
			sub, err := dir.OpenRoot(name)
			if err != nil {
				continue
			}
			err = listFlatDir(sub, out)
			_ = sub.Close()
			if err != nil {
				return err
			}
			continue
		}
		if isHex64(name) {
			st, err := dir.Lstat(name)
			if err == nil && st.Mode().IsRegular() {
				*out = append(*out, listEntry{Name: name, Size: st.Size()})
			}
		}
	}
	return nil
}

func (s *resticStore) objectParent(kind, name string, create bool) (string, error) {
	if create {
		if err := ensureSubdir(s.dataDir, kind); err != nil {
			return "", err
		}
	}
	parent := filepath.Join(s.dataDir, kind)
	if kind == "data" {
		bucket := name[:2]
		if create {
			if err := ensureSubdir(parent, bucket); err != nil {
				return "", err
			}
		}
		parent = filepath.Join(parent, bucket)
	}
	return parent, nil
}

func (s *resticStore) handleObject(w http.ResponseWriter, r *http.Request, kind, name string) {
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		parent, err := s.objectParent(kind, name, false)
		if err != nil {
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}
		s.serveFile(w, r, parent, name)
	case http.MethodPost:
		parent, err := s.objectParent(kind, name, true)
		if err != nil {
			s.log.Error("ensure parent dir failed", "kind", kind, "error", err)
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}
		s.writeAtomic(w, r, parent, name)
	case http.MethodDelete:
		parent, err := s.objectParent(kind, name, false)
		if err != nil {
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}
		s.deleteFile(w, parent, name)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *resticStore) serveFile(w http.ResponseWriter, r *http.Request, dirPath, name string) {
	root, err := openRootStrict(dirPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	defer root.Close()
	if st, err := root.Lstat(name); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	} else if !st.Mode().IsRegular() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, syscall.ELOOP) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", st.ModTime(), f)
}

func (s *resticStore) writeAtomic(w http.ResponseWriter, r *http.Request, dirPath, name string) {
	root, err := openRootStrict(dirPath)
	if err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	defer root.Close()

	if st, err := root.Lstat(name); err == nil && !st.Mode().IsRegular() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	tmp := ".tmp-" + hex.EncodeToString(nonce[:])
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = root.Remove(tmp)
		}
	}()

	written, err := io.Copy(f, r.Body)
	if err != nil {
		http.Error(w, "incomplete upload", http.StatusBadRequest)
		return
	}
	if r.ContentLength >= 0 && written != r.ContentLength {
		http.Error(w, "truncated upload", http.StatusBadRequest)
		return
	}
	if err := f.Sync(); err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	if err := f.Close(); err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	if err := root.Rename(tmp, name); err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	cleanup = false
	w.WriteHeader(http.StatusOK)
}

func (s *resticStore) deleteFile(w http.ResponseWriter, dirPath, name string) {
	root, err := openRootStrict(dirPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	defer root.Close()
	st, err := root.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	if !st.Mode().IsRegular() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := root.Remove(name); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func openRootStrict(dirPath string) (*os.Root, error) {
	before, err := os.Lstat(dirPath)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dirPath)
	}
	root, err := os.OpenRoot(dirPath)
	if err != nil {
		return nil, err
	}
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		_ = root.Close()
		return nil, fmt.Errorf("%s changed during open", dirPath)
	}
	return root, nil
}

func openDirNoFollow(parent, name string) (*os.Root, error) {
	root, err := openRootStrict(parent)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	st, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", name)
	}
	return root.OpenRoot(name)
}

func ensureSubdir(parent, name string) error {
	root, err := openRootStrict(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Mkdir(name, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	st, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", name)
	}
	return nil
}

func regularExists(dirPath, name string) (bool, error) {
	root, err := openRootStrict(dirPath)
	if err != nil {
		return false, err
	}
	defer root.Close()
	st, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular file", name)
	}
	return true, nil
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isHex2(s string) bool {
	if len(s) != 2 {
		return false
	}
	for i := range 2 {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
