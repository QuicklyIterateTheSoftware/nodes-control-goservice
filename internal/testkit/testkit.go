// Package testkit is the service over a fresh test database, with a fake idp and a fake qits-system.
package testkit

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"qits.wohlben.eu/nodes-control-goservice/internal/bus"
	"qits.wohlben.eu/nodes-control-goservice/internal/ingress"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/nodes-control-goservice/migrations"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/downloadkey"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// Deployer is the service whose swarm service CoreService is one that no allotment holds up.
// Orchestrator is the service that runs cross-project backup and restore containers.
const (
	Deployer     = "dev-qits-deployments-goservice"
	Orchestrator = "dev-qits-orchestrator-goservice"
	CoreService  = "dev-core"
)

// Main runs a test package with the shared test Postgres.
func Main(m *testing.M) { os.Exit(pgtest.Run(m)) }

// OpenDB is a fresh, migrated database, dropped when t ends.
func OpenDB(t *testing.T) *db.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(pgtest.Database(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(context.Background(), pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pool
}

// The callers.
const (
	Environment = "dev"
	Domain      = "example.org"
	Admin       = "00000000-0000-4000-8000-0000000000ad"
	// QitsIdp is the client of qits-idp.
	QitsIdp = Environment + "-qits-idp-goservice"
)

// Env is the running service.
type Env struct {
	URL    string
	Pool   *db.Pool
	Nodes  *nodes.Nodes
	System *System
	Clock  *Clock
	Random *Random
	Log    *Log
	Idp    *Idp
	// Events are what the service published.
	Events *Events
	// Told are the changes of nodes that the live stream was told of.
	Told *Told
	// Store has the releases of the agent.
	Store *Store
	// Programs is what Serve takes in the place of Store, when it is set.
	Programs server.Programs
	// SigningKeys holds the daemon release-signing public keys for public-endpoint tests.
	SigningKeys *SigningKeysStore
	// MgmtCAPEM is the management client CA PEM for public-endpoint tests.
	MgmtCAPEM string
	// Outside is what a machine outside reaches.
	Outside *Outside
	// Ended are the download keys that the service said have ended.
	Ended *Ended
	// MirrorClients is qits-idp for the clients of the mirrors.
	MirrorClients *MirrorClients

	tokens atomic.Int64
	closed sync.Map // the addresses of the clients whose connections the service closed
}

// Closed says whether the service has closed its side of the client's connection c.
func (e *Env) Closed(c net.Conn) bool {
	_, ok := e.closed.Load(c.LocalAddr().String())
	return ok
}

// Start runs the service without rate limits. Nothing syncs by itself.
func Start(t *testing.T) *Env {
	t.Helper()
	return StartLimited(t, nil)
}

// StartLimited is Start with rate limits.
func StartLimited(t *testing.T, limits *server.Limits) *Env {
	t.Helper()
	e := &Env{Pool: OpenDB(t), System: &System{}, Clock: &Clock{}, Random: &Random{}, Log: &Log{}, Idp: NewIdp(t), Events: &Events{}, Told: &Told{}, Store: &Store{}, SigningKeys: NewSigningKeysStore(), MgmtCAPEM: testMgmtCAPEM(), Outside: &Outside{}, Ended: &Ended{}, MirrorClients: &MirrorClients{}}
	log := slog.New(slog.NewJSONHandler(e.Log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.Nodes = nodes.New(&nodes.Nodes{
		Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: Domain, Now: e.Clock.Now, Random: e.Random, Log: log,
		Announce: bus.Announce(e.Events, log), Changed: e.Told.add, DeviceRemoved: bus.Removed(e.Events), Happened: bus.Happened(e.Events), EndKey: e.Ended.end,
		MirrorVersion: MirrorVersion, MirrorClients: e.MirrorClients,
		Core:         nodes.CoreServices{Owner: Deployer, Names: []string{CoreService}},
		Orchestrator: Orchestrator,
	})
	e.Reset(t)
	e.Outside.service = e.Public(t, nil)
	e.URL = e.Serve(t, e.Nodes, limits)
	return e
}

// Serve starts the whole server for network, behind the same gate as in a deployment, and is its URL.
func (e *Env) Serve(t testing.TB, network *nodes.Nodes, limits *server.Limits) string {
	t.Helper()
	log := slog.New(slog.NewJSONHandler(e.Log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	validator := &auth.Validator{IdpURL: e.Idp.URL}
	client := &auth.ClientCredentials{TokenURL: e.Idp.URL + "/token", ClientID: "dev-nodes-control", ClientSecret: "secret"}
	var probes health.Registry
	probes.AddReadiness("database", network.Pool.Ping)
	outside := server.NewOutside("nodes.public."+Domain, cmp.Or(e.Outside.Port, "8443"))
	outside.HTTP.Transport = e.Outside
	outside.Pauses = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	e.Outside.at(outside.Join)
	if e.Outside.None {
		outside.Join = ""
	}
	var agents server.Programs = e.Store
	if e.Programs != nil {
		agents = e.Programs
	}
	api := server.New(server.Deps{Auth: validator, Nodes: network, Limits: limits, Programs: agents, SigningKeys: e.SigningKeys, MgmtCAPEM: e.MgmtCAPEM, Outside: outside, Hold: e.Outside.hold, Probes: &probes, Log: log, Environment: Environment})
	srv := httptest.NewUnstartedServer(ingress.Wrap(api, ingress.Options{CORS: true, Domain: Domain}.Gated(validator, client, log)))
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			e.closed.Store(c.RemoteAddr().String(), true)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	network.StartLive(ctx)
	t.Cleanup(cancel) // before the server ends, which waits for the open streams
	return srv.URL
}

// Public starts what the public ingress reaches, and is its URL.
func (e *Env) Public(t testing.TB, limits *server.Limits) string {
	t.Helper()
	log := slog.New(slog.NewJSONHandler(e.Log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var agents server.Programs = e.Store
	if e.Programs != nil {
		agents = e.Programs
	}
	srv := httptest.NewServer(server.Public(server.Deps{Auth: &auth.Validator{IdpURL: e.Idp.URL}, Nodes: e.Nodes, Limits: limits, Programs: agents, Log: log}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Reset goes back to an empty network and a qits-system without targets.
func (e *Env) Reset(t testing.TB) {
	t.Helper()
	e.Nodes.Usage = nil
	e.Exec(t, "DELETE FROM service")
	e.Exec(t, "DELETE FROM container_usage_series")
	e.Exec(t, "DELETE FROM swarm")
	e.Exec(t, "DELETE FROM system_target")
	e.Exec(t, "SELECT set_config('nodes.delete', 'on', true); DELETE FROM node") // without arguments it is one transaction
	e.Exec(t, "DELETE FROM join_script")
	e.Exec(t, "DELETE FROM device")
	e.Exec(t, "DELETE FROM device_entrance_lost")
	e.Exec(t, "DELETE FROM deleted_person")
	e.Exec(t, "DELETE FROM mirror_client")
	e.MirrorClients.reset()
	e.Exec(t, "UPDATE network SET revision = 0")
	e.Exec(t, "UPDATE workload SET revision = 0")
	e.Exec(t, "DELETE FROM service_key")
	e.Exec(t, "INSERT INTO service_key (seed, created_at) VALUES ($1, now())", []byte(signer("the control service").Seed()))
	e.Exec(t, "DELETE FROM download_key")
	e.Exec(t, "INSERT INTO download_key (seed, created_at) VALUES ($1, now())", []byte(IssuerKey().Seed()))
	e.Exec(t, "DELETE FROM ended_download_key")
	e.System.Set()
	e.System.Fail(nil)
	e.Clock.Set(time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC))
	e.Random.reset()
	e.Ended.Take()
	e.Quiet(t)
	e.Store.Reset()
	e.Store.Release("2026.1224.93000")
}

// Quiet forgets every change so far, as if it had been told long ago.
func (e *Env) Quiet(t testing.TB) {
	t.Helper()
	e.Exec(t, "DELETE FROM untold")
	e.Exec(t, "DELETE FROM happening")
	e.Exec(t, "UPDATE network SET told_at = NULL")
	e.Events.Take()
	e.Told.Take()
}

// Exec runs one statement on the service's database.
func (e *Env) Exec(t testing.TB, sql string, args ...any) {
	t.Helper()
	if _, err := e.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// ID is the id of the n-th target.
func ID(n int) string { return fmt.Sprintf("0198c0de-0000-7000-8000-%012d", n) }

// Key is a public key that name stands for.
func Key(name string) string {
	return base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%-32.32s", name))
}

// Sync sets the targets and takes them over. The n-th has the id ID(n), from 1; "" leaves one out.
func (e *Env) Sync(t testing.TB, names ...string) {
	t.Helper()
	var targets []system.Target
	for i, name := range names {
		if name != "" {
			targets = append(targets, system.Target{ID: ID(i + 1), Name: name})
		}
	}
	e.System.Set(targets...)
	if err := e.Nodes.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Delete deletes a node from the list, whatever is still on its machine.
func (e *Env) Delete(t testing.TB, node string) {
	t.Helper()
	e.Must(t, Admin, "DELETE", "/nodes/api/nodes/"+node+"/entry?leaveBehind=true", nil, nil)
}

// Gateway makes target a gateway, once it joins.
func (e *Env) Gateway(t testing.TB, target string) {
	t.Helper()
	e.Must(t, Admin, "PUT", "/nodes/api/nodes/"+target+"/public-addresses", map[string]any{"addresses": []any{
		map[string]any{"address": "203.0.113.7", "port": 27812},
	}}, nil)
}

// Token makes a join token.
func (e *Env) Token(t testing.TB, target string) string {
	t.Helper()
	var out struct{ Token string }
	e.Must(t, Admin, "POST", "/nodes/api/join-tokens", map[string]any{"target": target}, &out)
	return out.Token
}

// Join joins target with the key of name.
func (e *Env) Join(t testing.TB, target, name string) {
	t.Helper()
	e.Must(t, "", "POST", "/join", JoinBody(e.Token(t, target), name), nil)
}

// Report sends what the agent of node on the machine name reports: it listens on port and has addresses.
// paths are its ways to the peers.
func (e *Env) Report(t testing.TB, node, name string, port int, addresses []string, paths ...map[string]any) {
	t.Helper()
	e.Must(t, "", "PUT", "/nodes/api/agent/report", ReportBody(port, addresses, paths...), nil, e.Agent(t, node, name)...)
}

// AgentVersion is the version of every agent here.
const AgentVersion = "2026.1224.93000"

// ReportBody is an agent's report.
func ReportBody(port int, addresses []string, paths ...map[string]any) map[string]any {
	list := []any{}
	for _, a := range addresses {
		list = append(list, map[string]any{"address": a, "interface": "eth0", "kind": "lan"})
	}
	if paths == nil {
		paths = []map[string]any{}
	}
	return map[string]any{"agentVersion": AgentVersion, "port": port, "wsl2Nat": false, "addresses": list, "paths": paths}
}

// JoinBody is the join request of the machine name, as the agent sends it: the download key before the secret and the
// service's key after it stay on the machine.
func JoinBody(token, name string) map[string]any {
	return map[string]any{"token": Secret(token), "publicKey": Key(name), "signingKey": SigningKey(name)}
}

// Secret is a join token without its download key and the service's key.
func Secret(token string) string {
	if key, ok := downloadkey.FromToken(token, nodes.TokenPrefix); ok {
		token = nodes.TokenPrefix + strings.TrimPrefix(token, nodes.TokenPrefix+key+"~")
	}
	token, _, _ = strings.Cut(token, ".")
	return token
}

// ServiceKey is the service's public key in a join token, as it stands there.
func ServiceKey(token string) string { return token[strings.LastIndex(token, ".")+1:] }

// IssuerKey is the key that signs the download keys here. It must be in no recording.
func IssuerKey() ed25519.PrivateKey { return signer("the download keys") }

func signer(name string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte(name))
	return ed25519.NewKeyFromSeed(seed[:])
}

// SigningKey is the public key of the agent on the machine name.
func SigningKey(name string) string {
	return base64.StdEncoding.EncodeToString(signer(name).Public().(ed25519.PublicKey))
}

// Claims are those of a good token of the agent of node.
func (e *Env) Claims(node string) jwt.MapClaims {
	now := e.Clock.Now()
	return jwt.MapClaims{
		"sub": node, "aud": e.Nodes.AgentAudience(), "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
		"jti": fmt.Sprintf("a-token-id-%06d", e.tokens.Add(1)),
	}
}

// Sign signs claims as the machine name.
func Sign(t testing.TB, name string, claims jwt.MapClaims) string {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(signer(name))
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// Agent is the header of a call by the agent of node on the machine name, and more headers.
func (e *Env) Agent(t testing.TB, node, name string, more ...string) []string {
	t.Helper()
	return append([]string{"Nodes-Agent-Token", Sign(t, name, e.Claims(node))}, more...)
}

// Bearer is a token for a caller: "" nobody, a client, a client with the project of its service ("qits-workspaces of qits"),
// Admin, or a role.
func (e *Env) Bearer(t testing.TB, caller string) string {
	switch {
	case caller == "":
		return ""
	case caller == Admin:
		return e.Idp.Mint(t, caller, "qits:admin")
	case strings.HasPrefix(caller, "phone "): // "phone <its id> of <a person or role>": the token of the qits app on it
		phone, of, _ := strings.Cut(strings.TrimPrefix(caller, "phone "), " of ")
		claims := jwt.MapClaims{"credential_type": "cli", "peer_id": phone}
		if strings.HasPrefix(of, "qits:") {
			return e.Idp.mint(t, "a-"+of, claims, of)
		}
		return e.Idp.mint(t, of, claims)
	case strings.HasPrefix(caller, "person "): // their id, with no role
		return e.Idp.mint(t, strings.TrimPrefix(caller, "person "), jwt.MapClaims{"credential_type": "cli"})
	case strings.HasPrefix(caller, "acting "): // the token of a client that somebody exchanged
		client := strings.TrimPrefix(caller, "acting ")
		return e.Idp.mint(t, client, jwt.MapClaims{"act": map[string]string{"sub": "dev-qits-egress"}}, "clients/"+client, "qits:system")
	case strings.HasPrefix(caller, "runner "):
		return e.Idp.Runner(t, strings.TrimPrefix(caller, "runner "))
	case strings.HasPrefix(caller, "qits:"):
		return e.Idp.Mint(t, "a-"+caller, caller)
	}
	if client, project, ok := strings.Cut(caller, " of "); ok {
		return e.Idp.mint(t, client, jwt.MapClaims{"service_project": project}, "clients/"+client, "qits:system")
	}
	return e.Idp.Mint(t, caller, "clients/"+caller, "qits:system")
}

// Call sends one request. headers are name, value, name, value.
func (e *Env) Call(t testing.TB, caller, method, path string, body any, headers ...string) (int, http.Header, []byte) {
	t.Helper()
	var in io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		in = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		in = bytes.NewReader(raw)
	}
	r, err := http.NewRequest(method, e.URL+path, in)
	if err != nil {
		t.Fatal(err)
	}
	if token := e.Bearer(t, caller); token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, res.Header, out
}

// Must is a Call that succeeds; its answer goes into out.
func (e *Env) Must(t testing.TB, caller, method, path string, body, out any, headers ...string) {
	t.Helper()
	status, _, raw := e.Call(t, caller, method, path, body, headers...)
	if status/100 != 2 {
		t.Fatalf("%s %s: %d %s", method, path, status, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal(err)
		}
	}
}

// Refused is a Call that is refused with status and code.
func (e *Env) Refused(t testing.TB, status int, code, caller, method, path string, body any, headers ...string) {
	t.Helper()
	got, _, raw := e.Call(t, caller, method, path, body, headers...)
	var problem struct{ Code, Message string }
	_ = json.Unmarshal(raw, &problem)
	if got != status || problem.Code != code || problem.Message == "" {
		t.Errorf("%s %s: %d %s, want %d %s", method, path, got, raw, status, code)
	}
}

// Store has one release of the agent, which is a short text, and remembers past releases for Open.
type Store struct {
	mu      sync.Mutex
	version string
	build   string
	history map[string]map[string][]byte
	// daemons maps daemon name (e.g. "public-ingress-linux-amd64") -> ordered versions (newest first) -> bytes.
	daemonOrder map[string][]string
	daemons     map[string]map[string][]byte
	// OpenErr, when non-nil, is returned by Open.
	OpenErr error
	// Extra makes the programs larger.
	Extra []byte
	// Real gives other programs, those that run on a machine (docs/trials/update-trial.sh); nil for the texts.
	Real func(platform string) (programs.Program, bool)
}

// Reset forgets past releases and OpenErr.
func (s *Store) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history, s.daemonOrder, s.daemons, s.OpenErr = nil, nil, nil, nil
}

// ReleasePublicIngress adds a public-ingress release (amd64 + arm64 binaries, and .sig files when signed is true).
func (s *Store) ReleasePublicIngress(version string, signed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.daemonOrder == nil {
		s.daemonOrder = map[string][]string{}
		s.daemons = map[string]map[string][]byte{}
	}
	put := func(name string, content []byte) {
		if s.daemons[name] == nil {
			s.daemons[name] = map[string][]byte{}
		}
		if _, exists := s.daemons[name][version]; !exists {
			s.daemonOrder[name] = append([]string{version}, s.daemonOrder[name]...)
		}
		s.daemons[name][version] = content
	}
	for _, platform := range programs.Platforms {
		put("public-ingress-"+platform, []byte("public-ingress "+version+" for "+platform+"\n"))
		if signed {
			sig := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, ed25519.SignatureSize)) + "\n"
			put("public-ingress-"+platform+".sig", []byte(sig))
		}
	}
}

// List is that of programs.Programs.
func (s *Store) List(_ context.Context, name string) ([]programs.Release, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.OpenErr != nil {
		return nil, s.OpenErr
	}
	versions := s.daemonOrder[name]
	if len(versions) == 0 {
		return nil, errors.New("nothing is released")
	}
	out := make([]programs.Release, 0, len(versions))
	for _, v := range versions {
		sum := sha256.Sum256(s.daemons[name][v])
		out = append(out, programs.Release{Version: v, SHA256: hex.EncodeToString(sum[:])})
	}
	return out, nil
}

// SigningKeysStore is an in-memory server.SigningKeys for tests.
type SigningKeysStore struct {
	mu   sync.Mutex
	Keys []string
	Err  error
}

// NewSigningKeysStore returns a store pre-populated with one valid Ed25519 public key.
func NewSigningKeysStore() *SigningKeysStore {
	pub := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x11}, ed25519.PublicKeySize))
	return &SigningKeysStore{Keys: []string{pub}}
}

func (s *SigningKeysStore) DaemonSigningKeys(_ context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return nil, s.Err
	}
	return slices.Clone(s.Keys), nil
}

func testMgmtCAPEM() string {
	pub, priv, err := ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{0x77}, ed25519.SeedSize)))
	if err != nil {
		panic(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-mgmt-ca"},
		NotBefore:             time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2035, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// Release makes version the newest; "" is a store that has not been read.
func (s *Store) Release(version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.version, s.build = version, version
	if version != "" {
		if s.history == nil {
			s.history = map[string]map[string][]byte{}
		}
		perPlatform := map[string][]byte{}
		for _, platform := range programs.Platforms {
			content := []byte("nodes-agent " + version + " for " + platform + "\n")
			content = append(content, s.Extra...)
			perPlatform[platform] = content
		}
		s.history[version] = perPlatform
	}
}

// Prune removes version from the store's history so Open returns programs.ErrNotFound.
func (s *Store) Prune(version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.history, version)
}

// Open is that of programs.Programs.
func (s *Store) Open(_ context.Context, name, version string) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.OpenErr != nil {
		return nil, 0, s.OpenErr
	}
	if content, ok := s.daemons[name][version]; ok {
		return io.NopCloser(bytes.NewReader(content)), int64(len(content)), nil
	}
	platform, ok := strings.CutPrefix(name, "nodes-agent-")
	if !ok {
		return nil, 0, programs.ErrNotFound
	}
	content, ok := s.history[version][platform]
	if !ok {
		return nil, 0, programs.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(content)), int64(len(content)), nil
}

// ReleaseUnchanged makes version the newest, with the agent of the release before.
func (s *Store) ReleaseUnchanged(version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.version = version
}

// Build is the build of the agent in the release version.
func Build(version string) string {
	sum := sha256.Sum256([]byte(version))
	return hex.EncodeToString(sum[:])
}

// Get is that of programs.Programs.
func (s *Store) Get(platform string) (programs.Program, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Real != nil {
		return s.Real(platform)
	}
	content := []byte("nodes-agent " + s.version + " for " + platform + "\n")
	content = append(content, s.Extra...)
	build := ""
	if s.build != "" {
		build = Build(s.build)
	}
	sum := sha256.Sum256(content)
	return programs.Program{Version: s.version, SHA256: hex.EncodeToString(sum[:]), Build: build, Content: content}, s.version != ""
}

// Outside stands for the public ingress.
type Outside struct {
	// None is a deployment without a public host. It is read by Env.Serve.
	None bool
	// Port is that of the public ingress, "" for 8443. It is read by Env.Serve.
	Port string

	service string
	mu      sync.Mutex
	join    string
	fail    map[string]int
	holds   Holds
	asked   int
}

// Holds are those that invitations took of the public address.
type Holds struct{ Open, Taken int }

func (o *Outside) hold() func() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.holds.Open++
	o.holds.Taken++
	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.holds.Open--
	}
}

// Seen is how the public address was held so far, and how many requests went there.
func (o *Outside) Seen() (Holds, int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.holds, o.asked
}

func (o *Outside) at(join string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.join = join
}

// Fail has everything at the public host answer with status, 0 with none at all, and http.StatusOK as usual.
func (o *Outside) Fail(host string, status int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fail == nil {
		o.fail = map[string]int{}
	}
	o.fail[host] = status
}

func (o *Outside) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") != "" {
		return nil, errors.New("a credential leaves the platform")
	}
	o.mu.Lock()
	status, failing := o.fail[r.URL.Host]
	join, held := o.join, o.holds.Open > 0
	o.asked++
	o.mu.Unlock()
	if !held {
		return nil, errors.New("asked without a hold")
	}
	if failing && status == 0 {
		return nil, errors.New("connection refused")
	}
	if failing && status != http.StatusOK {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	}
	switch r.Method + " " + r.URL.String() {
	case "GET " + join + "/join/sh":
		// The public ingress checks the key, and takes it off.
		key, err := downloadkey.Parse(r.Header.Get("Qits-Key"))
		if err != nil || !key.Verify(IssuerKey().Public().(ed25519.PublicKey)) {
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
		}
		to, err := http.NewRequestWithContext(r.Context(), r.Method, o.service+"/join/sh", nil)
		if err != nil {
			return nil, err
		}
		return http.DefaultTransport.RoundTrip(to)
	case "POST " + join + "/join":
		to, err := http.NewRequestWithContext(r.Context(), r.Method, o.service+"/join", r.Body)
		if err != nil {
			return nil, err
		}
		to.Header = r.Header
		return http.DefaultTransport.RoundTrip(to)
	}
	return nil, fmt.Errorf("nobody is at %s %s", r.Method, r.URL)
}

// Ended keeps the download keys that the service said have ended, by id with their expiry.
type Ended struct {
	mu   sync.Mutex
	keys map[string]time.Time
}

func (k *Ended) end(id string, until time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.keys == nil {
		k.keys = map[string]time.Time{}
	}
	k.keys[id] = until
}

// Take is what was said since the last call.
func (k *Ended) Take() map[string]time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := k.keys
	k.keys = nil
	return out
}

// Events keeps what is published.
type Events struct {
	mu   sync.Mutex
	sent []eventstream.Event
	err  error
}

// Fail makes every publishing end with err, until it is nil.
func (s *Events) Fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// Publish is that of an event bus. An event that does not say how long it is kept is refused and not recorded.
func (s *Events) Publish(_ context.Context, e eventstream.Event) (string, error) {
	if !e.Keep.Declared() {
		return "", fmt.Errorf("%s does not say how long it is kept", e.Name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return "", s.err
	}
	s.sent = append(s.sent, e)
	return "", nil
}

// Take is what was published since the last call, of the events with one of names when there are any.
func (s *Events) Take(names ...string) []eventstream.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.DeleteFunc(s.sent, func(e eventstream.Event) bool { return names != nil && !slices.Contains(names, e.Name) })
	s.sent = nil
	return out
}

// Told keeps what is told of changed nodes.
type Told struct {
	mu  sync.Mutex
	all [][]nodes.Changes
}

func (s *Told) add(_ context.Context, changes []nodes.Changes) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, changes)
}

// Take is what was told since the last call, each telling by itself.
func (s *Told) Take() [][]nodes.Changes {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.all
	s.all = nil
	return out
}

// System is a qits-system in memory.
type System struct {
	mu      sync.Mutex
	targets []system.Target
	err     error
}

// Set makes these the targets.
func (s *System) Set(targets ...system.Target) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.targets = targets
}

// Fail lets every read fail; nil ends it.
func (s *System) Fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *System) Targets(context.Context) ([]system.Target, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.targets), s.err
}

// Clock stands still.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// Now is the time that was set.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Set sets it.
func (c *Clock) Set(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// Add moves it on.
func (c *Clock) Add(d time.Duration) { c.Set(c.Now().Add(d)) }

// Random counts, so that recordings are the same each time.
type Random struct {
	mu sync.Mutex
	n  byte
}

func (r *Random) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n = 0
}

func (r *Random) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	for i := range p {
		p[i] = r.n
	}
	return len(p), nil
}

// Log keeps what the service logs.
type Log struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *Log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// Idp is a fake qits-idp signing RS256 tokens for contract and integration tests.
type Idp struct {
	URL string
	key *rsa.PrivateKey
	srv *httptest.Server
}

// NewIdp starts a fake qits-idp for the duration of t.
func NewIdp(t testing.TB) *Idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &Idp{key: key}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	idp.srv = srv
	idp.URL = srv.URL + "/idp"
	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":   idp.URL,
			"jwks_uri": idp.URL + "/jwks",
		})
	})
	mux.HandleFunc("GET /idp/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{{
				"kty": "RSA",
				"kid": "k1",
				"use": "sig",
				"n":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}},
		})
	})
	return idp
}

// Mint signs a token for sub holding roles.
func (i *Idp) Mint(t testing.TB, sub string, roles ...string) string {
	t.Helper()
	return i.mint(t, sub, nil, roles...)
}

// Runner is the token of the runner of a target.
func (i *Idp) Runner(t testing.TB, target string) string {
	t.Helper()
	return i.mint(t, "dyn-runner", jwt.MapClaims{"context_kind": "target-runner", "context_id": target}, "qits:target-runner")
}

func (i *Idp) mint(t testing.TB, sub string, more jwt.MapClaims, roles ...string) string {
	t.Helper()
	c := jwt.MapClaims{
		"iss":    i.URL,
		"aud":    auth.Audience,
		"sub":    sub,
		"exp":    time.Now().Add(time.Hour).Unix(),
		"iat":    time.Now().Unix(),
		"groups": roles,
	}
	maps.Copy(c, more)
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(i.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// AgentKey is the key that the agent on the machine name signs with.
func AgentKey(name string) ed25519.PrivateKey { return signer(name) }
