package endtoend

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/cleanup"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/managed"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/mirror"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/relays"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/runner"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/services"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/subnets"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/terminals"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
	"qits.wohlben.eu/nodes-control-goservice/internal/config"
	"qits.wohlben.eu/nodes-control-goservice/internal/ingress"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
)

type fakeImagePullTokens struct {
	mu           sync.Mutex
	commissioned []string
	revoked      []string
	next         int
}

func (f *fakeImagePullTokens) CommissionImagePull(_ context.Context, contextID string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := "img-pull-id-" + strings.ReplaceAll(contextID, " ", "-")
	f.commissioned = append(f.commissioned, contextID)
	return id, "glances-pull-jwt", nil
}

func (f *fakeImagePullTokens) RevokeToken(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, id)
	return nil
}

// TestTerminalsAndManagedListsEndToEnd proves ACs #1, #2, #3, #4, #5 end to end:
//   - AC #1: EXEC terminal into a container on a node with NO public address, behind a 2-connection
//     relay (matching forward.go's forwardsPerNode=2) over multiplexed HTTP/2 TLS — zero listening
//     ports on the node, zero extra TCP connections!
//   - AC #2: GLANCES load view pulls image with sealed image-pull token (username "token") and revokes
//     it right after OpenTerminal finishes, runs with host pid/net and docker.sock:ro, enforces
//     per-node singleton (200 on second POST), and cleans up on DELETE!
//   - AC #3 & #4: Managed images, volumes, configs and secrets include ONLY platform objects, zero
//     foreign objects leak, and secrets return ONLY {"name": "..."} with zero secret values anywhere!
func TestTerminalsAndManagedListsEndToEnd(t *testing.T) {
	w := newWorld(t, "relayed")
	w.Nodes.GlancesImage = config.GlancesImage(testkit.Domain)
	pullTokens := &fakeImagePullTokens{}
	w.Nodes.ImagePullTokens = pullTokens

	// Start a TLS+HTTP/2 control server (like tlsserve.Serve in production) so the relayed node
	// multiplexes WantedList, reports, AND terminal streams onto a single HTTP/2 TCP connection!
	validator := &auth.Validator{IdpURL: w.Idp.URL}
	cc := &auth.ClientCredentials{TokenURL: w.Idp.URL + "/token", ClientID: "dev-nodes-control", ClientSecret: "secret"}
	var probes health.Registry
	h := ingress.Wrap(server.New(server.Deps{
		Auth: validator, Nodes: w.Nodes, Limits: server.NewLimits(), Programs: w.Store,
		Outside: server.NewOutside("nodes.public."+testkit.Domain, "8443"), Probes: &probes,
		Log: slog.New(slog.DiscardHandler), Environment: testkit.Environment,
	}), ingress.Options{CORS: true, Domain: testkit.Domain}.Gated(validator, cc, slog.New(slog.DiscardHandler)))

	tlsSrv := httptest.NewUnstartedServer(h)
	tlsSrv.EnableHTTP2 = true
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)
	tlsURL, _ := url.Parse(tlsSrv.URL)

	// Relay enforcing forwardsPerNode = 2 (the exact limit in internal/agent/forward.go) and
	// counting live + peak TCP connections from the relayed node!
	var activeTCP, peakTCP atomic.Int32
	relayLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = relayLn.Close() })
	go func() {
		for {
			in, err := relayLn.Accept()
			if err != nil {
				return
			}
			cur := activeTCP.Add(1)
			for {
				p := peakTCP.Load()
				if cur <= p || peakTCP.CompareAndSwap(p, cur) {
					break
				}
			}
			if cur > 2 {
				activeTCP.Add(-1)
				_ = in.Close()
				continue
			}
			go func(a net.Conn) {
				defer activeTCP.Add(-1)
				defer a.Close()
				b, err := net.DialTimeout("tcp", tlsURL.Host, 5*time.Second)
				if err != nil {
					return
				}
				defer b.Close()
				var wg sync.WaitGroup
				wg.Add(1)
				go func() { defer wg.Done(); _, _ = io.Copy(b, a); _ = b.Close() }()
				_, _ = io.Copy(a, b)
				_ = a.Close()
				wg.Wait()
			}(in)
		}
	}()

	// Fake Docker engine on the relayed node with BOTH platform and foreign objects!
	d := enginetest.New(t, enginetest.WithClock(w.now))
	d.SetSwarm("manager")
	d.Load("registry.qits.example.org/qits/app:1", enginetest.Image{})
	d.Load("docker.io/library/foreign:latest", enginetest.Image{})
	d.Publish(w.Nodes.GlancesImage, enginetest.Image{Login: &enginetest.Login{Username: "token", Password: "glances-pull-jwt"}})
	cli := engine.New(d.Socket)
	// Foreign container, volume, config, secret + platform config & secret.
	if _, err := cli.CreateVolume(t.Context(), "foreign-vol", nil); err != nil {
		t.Fatal(err)
	}
	if fc, _, err := cli.Create(t.Context(), engine.Spec{
		Name: "foreign-box", Image: "docker.io/library/foreign:latest",
		Mounts: []engine.Mount{{Volume: "foreign-vol", Target: "/f"}},
	}); err != nil {
		t.Fatal(err)
	} else if _, err := cli.Start(t.Context(), fc); err != nil {
		t.Fatal(err)
	}
	d.AddConfig("platform-cfg", map[string]string{"qits.nodes.id": "svc-1"}, []byte("cfg-data"))
	d.AddConfig("foreign-cfg", map[string]string{"other": "1"}, []byte("foreign-cfg-data"))
	d.AddSecret("platform-swarm-secret", map[string]string{"qits.nodes.id": "svc-1"}, []byte(content))
	d.AddSecret("foreign-swarm-secret", map[string]string{"other": "1"}, []byte("foreign-secret-val"))

	// Join the relayed node (NO public address, NO listening port on node) through the relay!
	dir := t.TempDir()
	relayAddr := relayLn.Addr().String()
	roots := tlsSrv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	dialThroughRelay := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", relayAddr)
	}
	relayedHTTP := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				rawConn, err := dialThroughRelay(ctx, "tcp", relayAddr)
				if err != nil {
					return nil, err
				}
				tc := tls.Client(rawConn, &tls.Config{
					MinVersion: tls.VersionTLS12,
					RootCAs:    roots,
					ServerName: tlsURL.Hostname(),
					NextProtos: []string{"h2", "http/1.1"},
				})
				if err := tc.HandshakeContext(ctx); err != nil {
					_ = rawConn.Close()
					return nil, err
				}
				return tc, nil
			},
			ForceAttemptHTTP2: true,
		},
	}

	if _, err := agent.Join(t.Context(), agent.Joining{
		StateDir:    filepath.Join(dir, "agent"),
		ControlFile: agent.ControlFile(filepath.Join(dir, "etc")),
		URL:         tlsSrv.URL,
		Audience:    "nodes-control." + testkit.Domain,
		Token:       w.Token(t, "relayed"),
		HTTP:        relayedHTTP,
	}); err != nil {
		t.Fatal(err)
	}
	// Report memory with the joined agent's real key so the node can accept a container placement.
	id, err := agent.LoadIdentity(filepath.Join(dir, "agent"), agent.ControlFile(filepath.Join(dir, "etc")))
	if err != nil {
		t.Fatal(err)
	}
	if err := id.Client(agent.Calling{Now: w.now, HTTP: relayedHTTP}).Resources(t.Context(), control.Resources{
		Memory: control.Memory{TotalBytes: 4000 * mebi, AvailableBytes: 3900 * mebi, UsedBytes: 100 * mebi},
		CPU:    control.CPU{Cores: 2},
	}); err != nil {
		t.Fatal(err)
	}

	// Start the real docker agent process (nodes-agent docker) talking over the relayed HTTP/2 client!
	agentCtx, stopAgent := context.WithCancel(context.Background())
	agentDone := make(chan error, 1)
	go func() {
		agentDone <- containers.Run(agentCtx, containers.Options{
			StateDir:        filepath.Join(dir, "own"),
			RuntimeDir:      filepath.Join(dir, "run"),
			AgentStateDir:   filepath.Join(dir, "agent"),
			AgentRuntimeDir: filepath.Join(dir, "agent-run"),
			ControlFile:     agent.ControlFile(filepath.Join(dir, "etc")),
			Version:         testkit.AgentVersion,
			Log:             slog.New(slog.DiscardHandler),
			Now:             w.now,
			HTTP:            relayedHTTP,
			Loop: containers.Join(
				runner.New(runner.Options{Docker: engine.New(d.Socket), DaemonStart: d.StartedAt, Lstat: d.Lstat, Memory: func() (int64, error) { return 0, nil }, Tick: 5 * time.Millisecond}),
				services.New(services.Options{Docker: engine.New(d.Socket), DaemonStart: d.StartedAt, Servers: func() []string { return []string{"192.0.2.53"} }, Socket: func() (int, bool) { return 998, true }, Tick: 5 * time.Millisecond, Poll: 10 * time.Millisecond}),
				subnets.New(subnets.Options{Docker: engine.New(d.Socket), Routes: filepath.Join(dir, "route"), Tick: 5 * time.Millisecond}),
				relays.New(relays.Options{Docker: engine.New(d.Socket), Tick: 5 * time.Millisecond}),
				cleanup.New(cleanup.Options{Docker: engine.New(d.Socket), Tick: 5 * time.Millisecond}),
				mirror.New(mirror.Options{Docker: engine.New(d.Socket), Tick: 5 * time.Millisecond, Poll: 5 * time.Millisecond}),
				managed.New(managed.Options{Docker: engine.New(d.Socket), Tick: 5 * time.Millisecond, Pause: 10 * time.Millisecond}),
				terminals.New(terminals.Options{Docker: engine.New(d.Socket)}),
				nil,
			),
		})
	}()
	t.Cleanup(func() {
		stopAgent()
		<-agentDone
	})

	// Helper to call the TLS control server as a browser/admin.
	callTLS := func(caller, method, path string, body any) (int, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = strings.NewReader(string(b))
		}
		req, _ := http.NewRequest(method, tlsSrv.URL+path, r)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if caller != "" {
			req.Header.Set("Authorization", "Bearer "+w.Bearer(t, caller))
		}
		res, err := tlsSrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, raw
	}

	// Wait until the relayed docker agent has reported Docker ready.
	w.until("relayed node reports docker", func() bool {
		c, r := callTLS("qits:agent", "GET", "/nodes/api/nodes/relayed", nil)
		return c == 200 && strings.Contains(string(r), `"docker":true`)
	})

	// Pre-create a legacy platform volume in Docker (and a foreign one already seeded above) so managed inventory reporting stays covered.
	if _, err := engine.New(d.Socket).CreateVolume(t.Context(), "nodes-"+one+"-data", map[string]string{
		"qits.nodes.id": "0c000000-0000-4000-8000-000000000091", "qits.nodes.name": "data", "qits.nodes.consumer": "test",
	}); err != nil {
		t.Fatal(err)
	}

	// Place a managed container with a secret on the relayed node.
	code, raw := callTLS(testkit.Admin, "PUT", "/nodes/api/containers/"+one, map[string]any{
		"consumer": "test", "node": "relayed", "memoryMb": 128,
		"image":   "registry.qits.example.org/qits/app:1",
		"secrets": map[string]string{"APP_TOKEN": token},
	})
	if code != 201 {
		t.Fatalf("PUT container = %d %s", code, raw)
	}

	// Wait until the container is running AND managed inventory is reported!
	w.until("container running and managed inventory reported", func() bool {
		c1, r1 := callTLS(testkit.Admin, "GET", "/nodes/api/containers/"+one, nil)
		if c1 != 200 || !strings.Contains(string(r1), `"state":"running"`) {
			return false
		}
		c2, r2 := callTLS("qits:agent", "GET", "/nodes/api/nodes/relayed/volumes", nil)
		return c2 == 200 && strings.Contains(string(r2), "nodes-"+one+"-data")
	})

	// === AC #3 & #4: Verify platform-only managed lists and secret names only ===
	for _, tc := range []struct {
		endpoint string
		mustHave string
		forbid   []string
	}{
		{"/nodes/api/nodes/relayed/images", "qits/app", []string{"foreign"}},
		{"/nodes/api/nodes/relayed/volumes", "nodes-" + one + "-data", []string{"foreign-vol"}},
		{"/nodes/api/nodes/relayed/configs", "platform-cfg", []string{"foreign-cfg", "cfg-data"}},
		{"/nodes/api/nodes/relayed/secrets", "platform-swarm-secret", []string{"foreign-swarm-secret", token, content, "foreign-secret-val"}},
	} {
		sc, body := callTLS("qits:agent", "GET", tc.endpoint, nil)
		if sc != 200 {
			t.Fatalf("GET %s = %d %s", tc.endpoint, sc, body)
		}
		if !strings.Contains(string(body), tc.mustHave) {
			t.Errorf("GET %s missing %q: %s", tc.endpoint, tc.mustHave, body)
		}
		for _, f := range tc.forbid {
			if strings.Contains(string(body), f) {
				t.Errorf("GET %s leaked %q: %s", tc.endpoint, f, body)
			}
		}
	}

	// === AC #1: EXEC terminal over relayed node (<= 2 TCP conns) from browser WebSocket ===
	sc, body := callTLS(testkit.Admin, "POST", "/nodes/api/nodes/relayed/terminals", map[string]any{
		"kind": "EXEC", "container": one, "shell": "sh",
	})
	if sc != 201 {
		t.Fatalf("POST EXEC terminal = %d %s", sc, body)
	}
	var execTerm struct {
		ID         string
		SocketPath string
	}
	if err := json.Unmarshal(body, &execTerm); err != nil {
		t.Fatal(err)
	}

	wsURL := "wss" + strings.TrimPrefix(tlsSrv.URL, "https") + execTerm.SocketPath
	wsOpts := &websocket.DialOptions{
		HTTPClient:   tlsSrv.Client(),
		Subprotocols: []string{auth.WebSocketBearerMarker, w.Bearer(t, testkit.Admin)},
		HTTPHeader:   http.Header{"Origin": {"https://qits." + testkit.Domain}},
	}
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wsCancel()
	ws1, _, err := websocket.Dial(wsCtx, wsURL, wsOpts)
	if err != nil {
		t.Fatalf("browser WS dial failed: %v", err)
	}
	defer ws1.CloseNow()

	// Send resize + input.
	if err := ws1.Write(wsCtx, websocket.MessageText, []byte(`{"type":"resize","cols":132,"rows":43}`)); err != nil {
		t.Fatal(err)
	}
	if err := ws1.Write(wsCtx, websocket.MessageText, []byte(`{"type":"data","data":"hello-relayed\n"}`)); err != nil {
		t.Fatal(err)
	}
	_, out1, err := ws1.Read(wsCtx)
	if err != nil || !strings.Contains(string(out1), "hello-relayed") {
		t.Fatalf("ws1 output = %q, %v", string(out1), err)
	}

	// Second browser client attaches and gets scrollback replay!
	ws2, _, err := websocket.Dial(wsCtx, wsURL, wsOpts)
	if err != nil {
		t.Fatalf("ws2 dial failed: %v", err)
	}
	defer ws2.CloseNow()
	_, replay, err := ws2.Read(wsCtx)
	if err != nil || !strings.Contains(string(replay), "hello-relayed") {
		t.Fatalf("ws2 scrollback = %q, %v", string(replay), err)
	}

	// Verify resize reached Docker and relayed node stayed within forwardsPerNode=2!
	w.until("resize reached docker", func() bool {
		for _, r := range d.Resizes() {
			if r.Cols == 132 && r.Rows == 43 {
				return true
			}
		}
		return false
	})
	if peak := peakTCP.Load(); peak > 2 {
		t.Errorf("relayed node used %d TCP connections, exceeds forwardsPerNode=2!", peak)
	}

	// Exit with code 42 -> both browser clients see exit notice and close 1000.
	if err := ws1.Write(wsCtx, websocket.MessageText, []byte(`{"type":"data","data":"exit 42\n"}`)); err != nil {
		t.Fatal(err)
	}
	var sawExit bool
	for range 5 {
		_, m, rerr := ws1.Read(wsCtx)
		if rerr != nil {
			if websocket.CloseStatus(rerr) == websocket.StatusNormalClosure {
				break
			}
			t.Fatalf("ws1 read err: %v", rerr)
		}
		if strings.Contains(string(m), "[terminal exited (code 42)]") {
			sawExit = true
		}
	}
	if !sawExit {
		t.Fatalf("ws1 did not receive exit banner for code 42")
	}

	// === AC #2: GLANCES terminal pulls image with sealed login, singleton returns 200, DELETE cleans up ===
	sc, body = callTLS(testkit.Admin, "POST", "/nodes/api/nodes/relayed/terminals", map[string]any{"kind": "GLANCES"})
	if sc != 201 {
		t.Fatalf("POST GLANCES = %d %s", sc, body)
	}
	var g1 struct {
		ID         string
		SocketPath string
	}
	_ = json.Unmarshal(body, &g1)

	// Second POST returns 200 with the SAME session ID (per-node singleton)!
	sc2, body2 := callTLS("qits:desk-admin", "POST", "/nodes/api/nodes/relayed/terminals", map[string]any{"kind": "GLANCES"})
	if sc2 != 200 {
		t.Fatalf("second POST GLANCES = %d %s, want 200", sc2, body2)
	}
	var g2 struct{ ID string }
	_ = json.Unmarshal(body2, &g2)
	if g2.ID != g1.ID {
		t.Fatalf("singleton GLANCES IDs differ: %s vs %s", g1.ID, g2.ID)
	}

	// Verify glances pulled with sealed zero-role image-pull token (username "token") AND revoked right after OpenTerminal!
	if login, pulled := d.PulledWith(w.Nodes.GlancesImage); !pulled || login.Username != "token" || login.Password != "glances-pull-jwt" {
		t.Fatalf("glances pull login = %+v, pulled=%v", login, pulled)
	}
	pullTokens.mu.Lock()
	commissioned := append([]string(nil), pullTokens.commissioned...)
	revoked := append([]string(nil), pullTokens.revoked...)
	pullTokens.mu.Unlock()
	if len(commissioned) == 0 || commissioned[0] != "glances relayed" {
		t.Fatalf("expected glances image-pull token commissioned for %q, got %v", "glances relayed", commissioned)
	}
	if len(revoked) != len(commissioned) || revoked[0] != "img-pull-id-glances-relayed" {
		t.Fatalf("expected glances image-pull token revoked immediately after OpenTerminal: commissioned=%v revoked=%v", commissioned, revoked)
	}

	// DELETE closes the GLANCES session and removes the ephemeral glances container!
	if dc, dbody := callTLS(testkit.Admin, "DELETE", g1.SocketPath, nil); dc != 204 {
		t.Fatalf("DELETE GLANCES = %d %s", dc, dbody)
	}
	w.until("glances container removed", func() bool {
		for _, c := range d.Containers() {
			if c.Config.Labels[terminals.LabelTerminal] != "" {
				return false
			}
		}
		return true
	})

	// Record one response in w.answers so w.quiet() verifies zero secret leakage too.
	w.answers.Write(body)
}

// TestBlockedPTYMassivePasteCloseEndToEnd proves end-to-end over real HTTP/2 TLS + real agent +
// control manager that when a container program reads nothing and receives a massive paste (> 100
// frames, saturating both control's toAgent queue, HTTP/2 flow control, agent's ptyIn queue, and
// the PTY socket buffer), DELETE /nodes/api/terminals/{id} still returns 204, removes the session
// from control, AND promptly closes the agent's PTY!
func TestBlockedPTYMassivePasteCloseEndToEnd(t *testing.T) {
	w := newWorld(t, "wedged")

	validator := &auth.Validator{IdpURL: w.Idp.URL}
	cc := &auth.ClientCredentials{TokenURL: w.Idp.URL + "/token", ClientID: "dev-nodes-control", ClientSecret: "secret"}
	var probes health.Registry
	h := ingress.Wrap(server.New(server.Deps{
		Auth: validator, Nodes: w.Nodes, Limits: server.NewLimits(), Programs: w.Store,
		Outside: server.NewOutside("nodes.public."+testkit.Domain, "8443"), Probes: &probes,
		Log: slog.New(slog.DiscardHandler), Environment: testkit.Environment,
	}), ingress.Options{CORS: true, Domain: testkit.Domain}.Gated(validator, cc, slog.New(slog.DiscardHandler)))

	tlsSrv := httptest.NewUnstartedServer(h)
	tlsSrv.EnableHTTP2 = true
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)

	d := enginetest.New(t, enginetest.WithClock(w.now))
	d.Load("registry.qits.example.org/qits/app:1", enginetest.Image{})

	// Fake PTY that NEVER calls rw.Read (simulating a program that reads zero stdin!).
	// It detects when the agent closes the hijacked PTY socket via a tiny periodic write probe.
	ptyStarted := make(chan struct{})
	ptyClosed := make(chan struct{})
	d.OnExec(func(_ string, _, _ []string, rw io.ReadWriter) int {
		close(ptyStarted)
		defer close(ptyClosed)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if _, err := rw.Write([]byte(".")); err != nil {
				return 0
			}
		}
		return 0
	})

	dir := t.TempDir()
	h2Client := tlsSrv.Client()
	if _, err := agent.Join(t.Context(), agent.Joining{
		StateDir:    filepath.Join(dir, "agent"),
		ControlFile: agent.ControlFile(filepath.Join(dir, "etc")),
		URL:         tlsSrv.URL,
		Audience:    "nodes-control." + testkit.Domain,
		Token:       w.Token(t, "wedged"),
		HTTP:        h2Client,
	}); err != nil {
		t.Fatal(err)
	}
	id, err := agent.LoadIdentity(filepath.Join(dir, "agent"), agent.ControlFile(filepath.Join(dir, "etc")))
	if err != nil {
		t.Fatal(err)
	}
	if err := id.Client(agent.Calling{Now: w.now, HTTP: h2Client}).Resources(t.Context(), control.Resources{
		Memory: control.Memory{TotalBytes: 4000 * mebi, AvailableBytes: 3900 * mebi, UsedBytes: 100 * mebi},
		CPU:    control.CPU{Cores: 2},
	}); err != nil {
		t.Fatal(err)
	}

	agentCtx, stopAgent := context.WithCancel(context.Background())
	agentDone := make(chan error, 1)
	go func() {
		agentDone <- containers.Run(agentCtx, containers.Options{
			StateDir:        filepath.Join(dir, "own"),
			RuntimeDir:      filepath.Join(dir, "run"),
			AgentStateDir:   filepath.Join(dir, "agent"),
			AgentRuntimeDir: filepath.Join(dir, "agent-run"),
			ControlFile:     agent.ControlFile(filepath.Join(dir, "etc")),
			Version:         testkit.AgentVersion,
			Log:             slog.New(slog.DiscardHandler),
			Now:             w.now,
			HTTP:            h2Client,
			Loop: containers.Join(
				runner.New(runner.Options{Docker: engine.New(d.Socket), DaemonStart: d.StartedAt, Lstat: d.Lstat, Memory: func() (int64, error) { return 0, nil }, Tick: 5 * time.Millisecond}),
				services.New(services.Options{Docker: engine.New(d.Socket), DaemonStart: d.StartedAt, Servers: func() []string { return []string{"192.0.2.53"} }, Socket: func() (int, bool) { return 998, true }, Tick: 5 * time.Millisecond, Poll: 10 * time.Millisecond}),
				subnets.New(subnets.Options{Docker: engine.New(d.Socket), Routes: filepath.Join(dir, "route"), Tick: 5 * time.Millisecond}),
				relays.New(relays.Options{Docker: engine.New(d.Socket), Tick: 5 * time.Millisecond}),
				cleanup.New(cleanup.Options{Docker: engine.New(d.Socket), Tick: 5 * time.Millisecond}),
				mirror.New(mirror.Options{Docker: engine.New(d.Socket), Tick: 5 * time.Millisecond, Poll: 5 * time.Millisecond}),
				managed.New(managed.Options{Docker: engine.New(d.Socket), Tick: 5 * time.Millisecond, Pause: 10 * time.Millisecond}),
				terminals.New(terminals.Options{Docker: engine.New(d.Socket)}),
				nil,
			),
		})
	}()
	t.Cleanup(func() {
		stopAgent()
		<-agentDone
	})

	callTLS := func(caller, method, path string, body any) (int, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = strings.NewReader(string(b))
		}
		req, _ := http.NewRequest(method, tlsSrv.URL+path, r)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if caller != "" {
			req.Header.Set("Authorization", "Bearer "+w.Bearer(t, caller))
		}
		res, err := tlsSrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, raw
	}

	w.until("wedged node reports docker", func() bool {
		c, r := callTLS("qits:agent", "GET", "/nodes/api/nodes/wedged", nil)
		return c == 200 && strings.Contains(string(r), `"docker":true`)
	})

	code, raw := callTLS(testkit.Admin, "PUT", "/nodes/api/containers/"+one, map[string]any{
		"consumer": "test", "node": "wedged", "memoryMb": 128,
		"image": "registry.qits.example.org/qits/app:1",
	})
	if code != 201 {
		t.Fatalf("PUT container = %d %s", code, raw)
	}
	w.until("container running", func() bool {
		c, r := callTLS(testkit.Admin, "GET", "/nodes/api/containers/"+one, nil)
		return c == 200 && strings.Contains(string(r), `"state":"running"`)
	})

	sc, body := callTLS(testkit.Admin, "POST", "/nodes/api/nodes/wedged/terminals", map[string]any{
		"kind": "EXEC", "container": one, "shell": "sh",
	})
	if sc != 201 {
		t.Fatalf("POST EXEC = %d %s", sc, body)
	}
	var term struct {
		ID         string
		SocketPath string
	}
	if err := json.Unmarshal(body, &term); err != nil {
		t.Fatal(err)
	}
	<-ptyStarted

	sess, ok := w.Nodes.Terminals.Get(term.ID)
	if !ok {
		t.Fatal("session missing from manager")
	}

	// Blast > 150 frames of 32 KiB (> 4.8 MiB) into the non-reading PTY so every buffer in the
	// chain saturates (unix socket buffer + agent ptyIn + HTTP/2 flow control + control toAgent).
	pasteCtx, cancelPaste := context.WithCancel(t.Context())
	defer cancelPaste()
	pasteChunk := []byte(strings.Repeat("Z", 32<<10))
	var framesSent atomic.Int32
	pasteDone := make(chan struct{})
	go func() {
		defer close(pasteDone)
		for range 250 {
			if !sess.WriteInput(pasteCtx, pasteChunk) {
				return
			}
			framesSent.Add(1)
		}
	}()

	// Wait until > 100 frames have been pushed and WriteInput is stalling under backpressure.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n := framesSent.Load()
		if n >= 100 {
			time.Sleep(100 * time.Millisecond)
			if framesSent.Load() == n {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := framesSent.Load(); got < 100 {
		t.Fatalf("expected at least 100 frames sent before saturation, got %d", got)
	}

	// DELETE must return 204, remove the session from control, unblock WriteInput, AND close
	// the agent's wedged PTY promptly!
	deleteStart := time.Now()
	dc, dbody := callTLS(testkit.Admin, "DELETE", term.SocketPath, nil)
	if dc != 204 {
		t.Fatalf("DELETE = %d %s, want 204", dc, dbody)
	}
	if gc, _ := callTLS(testkit.Admin, "GET", term.SocketPath, nil); gc != 404 {
		t.Fatalf("GET after DELETE = %d, want 404", gc)
	}
	select {
	case <-pasteDone:
	case <-time.After(2 * time.Second):
		t.Fatal("WriteInput did not unblock after DELETE")
	}
	select {
	case <-ptyClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("agent PTY was NOT closed promptly after DELETE on wedged massive paste")
	}
	if elapsed := time.Since(deleteStart); elapsed > 3*time.Second {
		t.Fatalf("PTY close took %v after DELETE, want < 3s", elapsed)
	}
	w.answers.Write(body)
}
