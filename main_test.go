package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/certificate"
	"qits.wohlben.eu/nodes-control-goservice/internal/config"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const servedHost = "nodes.example.test"

func writeSelfSignedCert(t *testing.T) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test.local"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath
}

// tempDB makes a database for one test and runs setup in it.
func tempDB(t *testing.T, setup ...string) string {
	t.Helper()
	return pgtest.Database(t, func(ctx context.Context, dsn string) error {
		if len(setup) == 0 {
			return nil
		}
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			return err
		}
		defer conn.Close(ctx)
		for _, stmt := range setup {
			if _, err := conn.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}
		return nil
	})
}

// missingDB names a database that does not exist on the test server: the
// process's own database name, which no other process shares, with a suffix.
func missingDB(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(pgtest.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	u.Path += "_missing"
	return u.String()
}

// serviceEnv is the environment a deployment hands the service, with no certificate.
func serviceEnv(t *testing.T, dsn, idpURL string) {
	t.Helper()
	for k, v := range map[string]string{
		"QITS_DOMAIN":                     "example.test",
		"QITS_HTTP_ADDR":                  "127.0.0.1:0",
		"QITS_TLS_ADDR":                   "127.0.0.1:0",
		"QITS_CERTIFICATES_CLIENT_URL":    "https://127.0.0.1:1/a1",
		"QITS_ENVIRONMENT":                testkit.Environment,
		"QITS_EVENTS_URL":                 "http://127.0.0.1:1",
		"QITS_NODES_SYSTEM_URL":           "http://127.0.0.1:1/system",
		"QITS_RESOURCE_DB_URL":            dsn,
		"QITS_RESOURCE_EVENTSTREAM_URL":   tempDB(t),
		"QITS_RESOURCE_IDP_CLIENT_ID":     "test-client",
		"QITS_RESOURCE_IDP_CLIENT_SECRET": "test-secret",
		"QITS_RESOURCE_IDP_URL":           idpURL,
		"OTEL_EXPORTER_OTLP_ENDPOINT":     "",
		tlscert.EnvCertFile:               "",
		tlscert.EnvKeyFile:                "",
	} {
		t.Setenv(k, v)
	}
}

func TestTheServiceDoesNotStart(t *testing.T) {
	cert, key := writeSelfSignedCert(t)
	good := tempDB(t)
	for _, tc := range []struct {
		name string
		dsn  func(t *testing.T) string
		env  map[string]string
		want string
	}{
		{name: "configuration", env: map[string]string{"QITS_NODES_SYNC_EVERY": "bogus"}, want: "QITS_NODES_SYNC_EVERY"},
		{name: "idp client", env: map[string]string{"QITS_RESOURCE_IDP_CLIENT_ID": ""}, want: "no idp client configured"},
		{name: "half a certificate pair", env: map[string]string{tlscert.EnvCertFile: cert}, want: "half a certificate pair"},
		{name: "database", dsn: missingDB, want: "open the database"},
		{name: "migrations", dsn: func(t *testing.T) string { return tempDB(t, "CREATE TABLE schema_migrations (unexpected int)") }, want: "migrate the database"},
		{name: "environment", env: map[string]string{"QITS_ENVIRONMENT": ""}, want: "QITS_ENVIRONMENT"},
		{name: "no eventstream database", env: map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": ""}, want: "the eventstream database"},
		{name: "eventstream database", env: map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": missingDB(t)}, want: "open the eventstream database"},
		{name: "eventstream migrations", env: map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": tempDB(t, "CREATE TABLE schema_migrations (unexpected int)")}, want: "migrate the eventstream database"},
		{name: "listener", env: map[string]string{"QITS_HTTP_ADDR": "127.0.0.1:99999"}, want: "invalid port"},
		{name: "tls listener", env: map[string]string{tlscert.EnvCertFile: cert, tlscert.EnvKeyFile: key, "QITS_TLS_ADDR": "127.0.0.1:99999"}, want: "invalid port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := good
			if tc.dsn != nil {
				dsn = tc.dsn(t)
			}
			serviceEnv(t, dsn, "http://127.0.0.1:1/idp")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			err := runService(ctx, func(net.Addr, net.Addr) { t.Error("it listens") })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// The file that names the agent of this service is where the service looks for it, and one that is broken stops the start:
// the deployment fails then, and the service before it stays.
func TestTheBuildOfTheAgentIsInTheImage(t *testing.T) {
	dockerfile, err := os.ReadFile("docker/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dockerfile), " /agent-build "+agentBuild+"\n") {
		t.Errorf("docker/Dockerfile puts no file at %s", agentBuild)
	}
	was := agentBuild
	defer func() { agentBuild = was }()
	agentBuild = filepath.Join(t.TempDir(), "agent-build")
	if err := os.WriteFile(agentBuild, []byte("no build\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	serviceEnv(t, "", "http://127.0.0.1:1/idp")
	if err := runService(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "the build of the agent") {
		t.Errorf("it started: %v", err)
	}
}

// A new patch version of Go changes the agent, and so restarts it on every node. That happens by a commit, never by itself.
func TestTheCompilerOfTheAgentIsPinned(t *testing.T) {
	dockerfile, err := os.ReadFile("docker/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^ARG GO_IMAGE=\S+/golang:\d+\.\d+\.\d+$`).Match(dockerfile) || strings.Count(string(dockerfile), "golang:") != 1 ||
		!strings.Contains(string(dockerfile), "\nFROM ${GO_IMAGE} AS build\n") {
		t.Error("docker/Dockerfile does not build with one patch version of Go")
	}
}

func TestStartAnswersOneOnAFailedStart(t *testing.T) {
	serviceEnv(t, "postgres://unused", "http://127.0.0.1:1/idp")
	t.Setenv("QITS_NODES_SYNC_EVERY", "bogus")
	if code := start(); code != 1 {
		t.Fatalf("start() = %d, want 1", code)
	}
}

func TestStartAnswersZeroWhenSIGTERMStopsIt(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	serviceEnv(t, tempDB(t), "http://127.0.0.1:1/idp")
	t.Setenv("QITS_HTTP_ADDR", addr)

	done := make(chan int, 1)
	go func() { done <- start() }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/nodes/q/health/live")
		if err == nil {
			resp.Body.Close()
			break
		}
		select {
		case code := <-done:
			t.Fatalf("start() returned %d before it listened", code)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("start() never listened")
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGHUP) // ignored
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("start() = %d, want 0", code)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("SIGTERM did not stop start()")
	}
}

// call sends one request and returns its status and body.
func call(t *testing.T, client *http.Client, method, url, token string, headers map[string]string, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

// The whole service, with its certificate and the gate on. Nothing listens at the address of qits-system.
func TestTheServiceAsItIsDeployed(t *testing.T) {
	idp := testkit.NewIdp(t)
	dsn := tempDB(t)
	serviceEnv(t, dsn, idp.URL)
	cert, key := writeSelfSignedCert(t)
	t.Setenv(tlscert.EnvCertFile, cert)
	t.Setenv(tlscert.EnvKeyFile, key)
	t.Setenv(tlscert.EnvServedHosts, servedHost)
	store := storeOfAgents(t)
	defer store.Close()
	t.Setenv("QITS_NODES_ARTIFACTS_URL", store.URL)
	t.Setenv("QITS_NODES_AGENT_UPDATES", "agent")
	was := agentBuild
	defer func() { agentBuild = was }()
	agentBuild = filepath.Join(t.TempDir(), "agent-build")
	if err := os.WriteFile(agentBuild, []byte(testkit.Build("its own")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan [2]net.Addr, 1)
	ended := make(chan error, 1)
	go func() {
		ended <- runService(ctx, func(plain, secure net.Addr) { ready <- [2]net.Addr{plain, secure} })
	}()
	var addrs [2]net.Addr
	select {
	case addrs = <-ready:
	case err := <-ended:
		t.Fatalf("it ended: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("it does not listen")
	}
	if addrs[1] == nil {
		t.Fatal("no TLS with a certificate")
	}
	plain, secure := "http://"+addrs[0].String(), "https://"+addrs[1].String()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: servedHost}, //nolint:gosec // self-signed test certificate
	}}
	person := idp.Mint(t, "a-person", "qits:admin")
	host := map[string]string{"Host": servedHost}
	peers := "/nodes/api/agent/peers"
	device := `{"name":"phone","owner":"somebody","publicKey":"` + testkit.Key("phone") + `"}`
	for _, tc := range []struct {
		name, method, url, token string
		headers                  map[string]string
		want                     int
		body                     string
	}{
		{"readiness, anonymously", "GET", plain + "/nodes/q/health/ready", "", nil, 200, `"UP"`},
		{"the names, anonymously", "GET", plain + "/nodes/api/names?project=nodes", "", nil, 200, `"names":[]`},
		{"a join, anonymously", "POST", secure + "/join", "", host, 400, "invalid-request"},
		{"the nodes, anonymously", "GET", plain + "/nodes/api/nodes", "", nil, 401, ""},
		{"a path nothing serves, anonymously", "GET", plain + "/nodes/api/nothing", "", nil, 401, ""},
		{"the document, anonymously", "GET", plain + "/nodes/q/openapi", "", nil, 401, ""},
		{"the nodes for a person", "GET", plain + "/nodes/api/nodes", person, nil, 200, "[]"},
		{"another name over TLS", "GET", secure + "/nodes/q/health/ready", "", map[string]string{"Host": "other.qits.example.test"}, 421, ""},
		{"a node's list, unsigned", "GET", secure + peers, "", host, 401, "agent-refused"},
		{"a token with qits-system away", "POST", plain + "/nodes/api/join-tokens", person, map[string]string{"X-Body": `{"target":"laptop"}`}, 503, "system-unavailable"},
		{"a device for somebody else by an admin", "POST", plain + "/nodes/api/devices", person, map[string]string{"X-Body": device}, 403, "owner-refused"},
		{"the devices for another service", "GET", plain + "/nodes/api/devices", idp.Mint(t, "dev-qits-ci", "qits:system", "clients/dev-qits-ci"), nil, 403, "people-only"},
		{"a device for somebody else by the idp", "POST", plain + "/nodes/api/devices", idp.Mint(t, testkit.QitsIdp, "qits:system", "clients/"+testkit.QitsIdp), map[string]string{"X-Body": device}, 201, `"owner":"somebody"`},
	} {
		if code, body := call(t, client, tc.method, tc.url, tc.token, tc.headers, tc.headers["X-Body"]); code != tc.want || !strings.Contains(string(body), tc.body) {
			t.Errorf("%s = %d %s, want %d with %s", tc.name, code, body, tc.want, tc.body)
		}
	}
	theCycleOfAnAgent(t, client, secure, person)

	// A read that waits for a change does not hold up the shutdown.
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(t.Context(), `INSERT INTO node (id, target_name, name, address, public_key, signing_key, joined_at, revision)
		VALUES ($1, 'laptop', 'laptop', '100.97.0.9', $2, $3, now(), 1)`, testkit.ID(1), testkit.Key("a"), testkit.SigningKey("a")); err != nil {
		t.Fatal(err)
	}
	ask := func(id string, headers ...string) *http.Request {
		req, err := http.NewRequest("GET", secure+peers, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = servedHost
		req.Header.Set("Nodes-Agent-Token", testkit.Sign(t, "a", jwt.MapClaims{
			"sub": testkit.ID(1), "aud": "nodes-control.example.test", "jti": id,
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		}))
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		return req
	}
	res, err := client.Do(ask("the-first-token-id"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("a signed call: %d", res.StatusCode)
	}
	req := ask("the-second-token-id", "If-None-Match", res.Header.Get("ETag"), "Prefer", "wait=50")
	waited := make(chan int, 1)
	go func() {
		res, err := client.Do(req)
		if err != nil {
			waited <- 0
			return
		}
		res.Body.Close()
		waited <- res.StatusCode
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case status := <-waited:
		if status != http.StatusNotModified {
			t.Errorf("the waiting read ended with %d", status)
		}
	case <-time.After(5 * time.Second):
		t.Error("the waiting read goes on")
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("it does not stop")
	}
}

// theCycleOfAnAgent is all an agent does, through the certificate and the gate: it joins, reads its list and
// reports, and none of it has a credential of the platform. Its node is made with the invitation (nodes-143): qits-system is not there.
func theCycleOfAnAgent(t *testing.T, client *http.Client, base, person string) {
	t.Helper()
	id := ""
	step := func(method, path, token string, body any, out any) {
		t.Helper()
		headers := map[string]string{"Host": servedHost}
		if strings.HasPrefix(path, "/nodes/api/agent/") {
			headers["Nodes-Agent-Token"] = testkit.Sign(t, "box", jwt.MapClaims{
				"sub": id, "aud": "nodes-control.example.test", "jti": rand.Text(),
				"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
			})
		}
		var raw []byte
		if body != nil {
			var err error
			if raw, err = json.Marshal(body); err != nil {
				t.Fatal(err)
			}
		}
		code, answer := call(t, client, method, base+path, token, headers, string(raw))
		if code/100 != 2 {
			t.Fatalf("%s %s behind the gate: %d %s", method, path, code, answer)
		}
		if out != nil {
			if err := json.Unmarshal(answer, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var invited struct {
		Token string
		Node  struct{ ID string }
	}
	step("POST", "/nodes/api/join-tokens", person, map[string]any{"target": "box", "create": true}, &invited)
	id = invited.Node.ID
	step("POST", "/join", "", testkit.JoinBody(invited.Token, "box"), nil)
	var list struct{ Self struct{ ID string } }
	step("GET", "/nodes/api/agent/peers", "", nil, &list)
	step("PUT", "/nodes/api/agent/report", "", testkit.ReportBody(27812, []string{"192.168.1.5"}), nil)
	var node struct{ Report *struct{ Port int } }
	step("GET", "/nodes/api/nodes/box", person, nil, &node)
	if list.Self.ID != id || node.Report == nil || node.Report.Port != 27812 {
		t.Errorf("list %+v, node %+v", list, node)
	}

	// Its updater gets the agent that belongs to this service, and not the newer one, whose deployment may be held.
	var update struct{ State, Version string }
	for end := time.Now().Add(20 * time.Second); update.State != "install" && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		step("POST", "/nodes/api/agent/update", "", map[string]any{"platform": "linux-amd64", "installed": testkit.Build("an old one"), "proven": true, "failed": nil}, &update)
	}
	if update.State != "install" || update.Version != "2027.101.1" {
		t.Errorf("%+v", update)
	}
	step("PUT", "/nodes/api/nodes/box/name", person, map[string]any{"name": "case"}, nil)
	step("DELETE", "/nodes/api/nodes/case/entry?leaveBehind=true", person, nil, nil)
}

// storeOfAgents has the agent of the service, and a newer one.
func storeOfAgents(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list := []any{}
		for _, one := range [][2]string{{"2027.102.1", "a newer one"}, {"2027.101.1", "its own"}} {
			content := one[0] + " nodes-agent-build:" + testkit.Build(one[1])
			if strings.HasSuffix(r.URL.Path, "/"+one[0]) {
				_, _ = io.WriteString(w, content)
				return
			}
			list = append(list, map[string]any{"version": one[0], "digest": fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content)))})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"versions": list})
	}))
}

func TestWhatStandsInFront(t *testing.T) {
	cfg := config.Config{Domain: "example.test", TLS: true, Gate: true, CORS: true}
	cert, key := writeSelfSignedCert(t)
	t.Setenv(tlscert.EnvCertFile, cert)
	t.Setenv(tlscert.EnvKeyFile, key)
	front := func(cfg config.Config) (cors, gate, session bool) {
		t.Helper()
		var holder *tlscert.Holder
		if cfg.TLS {
			var err error
			if holder, err = certificate.FromEnv(tlscert.Options{Tokens: &auth.ClientCredentials{}}); err != nil {
				t.Fatal(err)
			}
		}
		o := ingressOptions(cfg, holder, auth.NewValidator(), nil, slog.Default())
		return o.CORS, o.Gate != nil, o.Session != nil
	}
	if cors, gate, session := front(cfg); !cors || !gate || !session {
		t.Error("with a certificate something is missing")
	}
	cfg.Gate = false
	if cors, gate, session := front(cfg); !cors || gate || session {
		t.Error("the gate is off, and something of it is there")
	}
	cfg.TLS = false
	if cors, gate, session := front(cfg); cors || gate || session {
		t.Error("TLS is off, and something is in front")
	}
}
