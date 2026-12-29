package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/terminals"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// TestTerminalAuthorizationMatrix proves AC #5 and nodes-13:
// - qits:admin, qits:admin-agent, qits:desk-admin (non-service): ALLOWED
// - qits:system (plain service client): 403 FORBIDDEN on POST, WS GET, and DELETE!
// - qits:agent, qits:desk: 403 FORBIDDEN on POST, WS GET, and DELETE!
// - unauthenticated: 401 UNAUTHORIZED!
// - disallowed Origin on WS: 403 FORBIDDEN!
func TestTerminalAuthorizationMatrix(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)

	// Report terminal ability on alpha and a running managed container.
	put(t, e, cid(1), request(100, map[string]any{"image": "registry.qits.example.org/qits/app:1"}))
	reportWithTerminal := func() {
		e.Must(t, "", "PUT", wantedPath, map[string]any{
			"agentVersion": testkit.AgentVersion,
			"sealingKey":   alpha.key(),
			"revision":     1,
			"docker":       map[string]any{"version": "29.1.0", "swarm": "none", "kvm": false, "architecture": "amd64"},
			"abilities":    []string{"tmpfs", "swap", "process-sandbox", "terminal"},
			"containers": []map[string]any{{
				"id": cid(1), "generation": 1, "consumer": "test", "state": "running", "health": "none",
				"image": "registry.qits.example.org/qits/app:1",
			}},
			"volumes": []any{},
		}, nil, alpha.headers(t)...)
	}
	reportWithTerminal()

	// Start a tiny fake agent responder that answers any WantedTerminal on alpha.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		etag := ""
		seen := map[string]bool{}
		for ctx.Err() == nil {
			req, _ := http.NewRequestWithContext(ctx, "GET", e.URL+wantedPath, nil)
			if etag != "" {
				req.Header.Set("If-None-Match", etag)
				req.Header.Set("Prefer", "wait=2")
			}
			h := alpha.headers(t)
			for i := 0; i < len(h); i += 2 {
				req.Header.Set(h[i], h[i+1])
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			raw, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode == 200 {
				etag = res.Header.Get("ETag")
				var wl struct {
					Terminals []struct{ ID string }
				}
				_ = json.Unmarshal(raw, &wl)
				for _, wt := range wl.Terminals {
					if seen[wt.ID] {
						continue
					}
					seen[wt.ID] = true
					go func(id string) {
						pr, pw := io.Pipe()
						areq, _ := http.NewRequestWithContext(ctx, "POST", e.URL+"/nodes/api/agent/terminals/"+id, pr)
						ah := alpha.headers(t)
						areq.Header.Set(ah[0], ah[1])
						ares, err := http.DefaultClient.Do(areq)
						if err != nil {
							_ = pw.Close()
							return
						}
						defer ares.Body.Close()
						defer pw.Close()
						_ = terminals.WriteFrame(pw, terminals.FrameReady, nil)
						for {
							f, err := terminals.ReadFrame(ares.Body)
							if err != nil || f.Kind == terminals.FrameClose {
								return
							}
							if f.Kind == terminals.FrameData {
								_ = terminals.WriteFrame(pw, terminals.FrameData, f.Payload)
							}
						}
					}(wt.ID)
				}
			}
		}
	}()

	reqBody := map[string]any{"kind": "EXEC", "container": cid(1), "shell": "sh"}

	// 1. Forbidden callers on POST /nodes/api/nodes/alpha/terminals
	for _, tc := range []struct {
		name   string
		caller string
		want   int
	}{
		{"unauthenticated", "", 401},
		{"qits:system service client", "dev-qits-workspaces of qits", 403},
		{"qits:system plain client", "dev-qits-release", 403},
		{"qits:agent", "qits:agent", 403},
		{"qits:desk", "qits:desk", 403},
		{"stranger", "qits:stranger", 403},
	} {
		code, _, raw := e.Call(t, tc.caller, "POST", "/nodes/api/nodes/alpha/terminals", reqBody)
		if code != tc.want {
			t.Errorf("POST as %s: got %d (%s), want %d", tc.name, code, raw, tc.want)
		}
	}

	// 2. Allowed operator roles on POST, WS GET, and DELETE
	for _, opCaller := range []string{testkit.Admin, "qits:admin-agent", "qits:desk-admin"} {
		code, _, raw := e.Call(t, opCaller, "POST", "/nodes/api/nodes/alpha/terminals", reqBody)
		if code != 201 {
			t.Fatalf("POST as %s: got %d (%s), want 201", opCaller, code, raw)
		}
		var created struct {
			ID         string
			SocketPath string
		}
		if err := json.Unmarshal(raw, &created); err != nil {
			t.Fatal(err)
		}

		// Plain GET works for readers (including qits:agent).
		if gcode, _, _ := e.Call(t, "qits:agent", "GET", created.SocketPath, nil); gcode != 200 {
			t.Errorf("plain GET as qits:agent = %d, want 200", gcode)
		}

		// WS GET: qits:system, qits:agent, qits:desk MUST be 403; disallowed Origin MUST be 403!
		wsURL := "ws" + strings.TrimPrefix(e.URL, "http") + created.SocketPath
		for _, denied := range []string{"dev-qits-workspaces of qits", "qits:agent", "qits:desk"} {
			wctx, wcancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, resp, err := websocket.Dial(wctx, wsURL, &websocket.DialOptions{
				Subprotocols: []string{auth.WebSocketBearerMarker, e.Bearer(t, denied)},
				HTTPHeader:   http.Header{"Origin": {"https://qits." + testkit.Domain}},
			})
			wcancel()
			if err == nil || resp == nil || resp.StatusCode != 403 {
				t.Errorf("WS dial as %s: err=%v resp=%v, want 403", denied, err, resp)
			}
		}

		// Disallowed origins rejected with 403 even for admin!
		for _, badOrigin := range []string{"https://evil.example.com", "https://public.qits." + testkit.Domain} {
			wctx, wcancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, resp, err := websocket.Dial(wctx, wsURL, &websocket.DialOptions{
				Subprotocols: []string{auth.WebSocketBearerMarker, e.Bearer(t, opCaller)},
				HTTPHeader:   http.Header{"Origin": {badOrigin}},
			})
			wcancel()
			if err == nil || resp == nil || resp.StatusCode != 403 {
				t.Errorf("WS dial with origin %s: err=%v resp=%v, want 403", badOrigin, err, resp)
			}
		}

		// Allowed operator WS dial with Sec-WebSocket-Protocol: qits.bearer, <JWT> succeeds!
		wctx, wcancel := context.WithTimeout(context.Background(), 3*time.Second)
		conn, _, err := websocket.Dial(wctx, wsURL, &websocket.DialOptions{
			Subprotocols: []string{auth.WebSocketBearerMarker, e.Bearer(t, opCaller)},
			HTTPHeader:   http.Header{"Origin": {"https://qits." + testkit.Domain}},
		})
		if err != nil {
			wcancel()
			t.Fatalf("WS dial as %s failed: %v", opCaller, err)
		}
		_ = conn.Write(wctx, websocket.MessageText, []byte(`{"type":"data","data":"ok"}`))
		_, msg, err := conn.Read(wctx)
		wcancel()
		_ = conn.CloseNow()
		if err != nil || string(msg) != "ok" {
			t.Fatalf("WS echo as %s = %q, %v", opCaller, string(msg), err)
		}

		// DELETE refused for qits:system, qits:agent, qits:desk!
		for _, denied := range []string{"dev-qits-workspaces of qits", "qits:agent", "qits:desk"} {
			if dcode, _, _ := e.Call(t, denied, "DELETE", created.SocketPath, nil); dcode != 403 {
				t.Errorf("DELETE as %s = %d, want 403", denied, dcode)
			}
		}
		// DELETE allowed for operator!
		if dcode, _, _ := e.Call(t, opCaller, "DELETE", created.SocketPath, nil); dcode != 204 {
			t.Errorf("DELETE as %s = %d, want 204", opCaller, dcode)
		}
	}
}

func TestTerminalValidationAndRefusals(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "old")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	old := withDocker(t, e, 2, "old", 4000)

	// old agent has NO "terminal" ability -> 409 agent-too-old.
	code, _, raw := e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/old/terminals", map[string]any{"kind": "GLANCES"})
	if code != 409 || !strings.Contains(string(raw), "agent-too-old") {
		t.Fatalf("old agent: %d %s", code, raw)
	}
	_ = old

	// Upgrade alpha to report "terminal" ability and a stopped container.
	put(t, e, cid(1), request(100, map[string]any{"image": "registry.qits.example.org/qits/app:1"}))
	e.Must(t, "", "PUT", wantedPath, map[string]any{
		"agentVersion": testkit.AgentVersion,
		"sealingKey":   alpha.key(),
		"revision":     1,
		"docker":       map[string]any{"version": "29.1.0", "swarm": "none", "kvm": false, "architecture": "amd64"},
		"abilities":    []string{"terminal"},
		"containers": []map[string]any{{
			"id": cid(1), "generation": 1, "consumer": "test", "state": "stopped", "health": "none",
			"image": "registry.qits.example.org/qits/app:1",
		}},
		"volumes": []any{},
	}, nil, alpha.headers(t)...)

	// Stopped container -> 409 container-not-running.
	if code, _, raw := e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/alpha/terminals", map[string]any{"kind": "EXEC", "container": cid(1)}); code != 409 || !strings.Contains(string(raw), "container-not-running") {
		t.Fatalf("stopped container: %d %s", code, raw)
	}
	// Unknown / foreign container -> 404 unknown-container.
	if code, _, raw := e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/alpha/terminals", map[string]any{"kind": "EXEC", "container": "foreign-docker-id"}); code != 404 || !strings.Contains(string(raw), "unknown-container") {
		t.Fatalf("foreign container: %d %s", code, raw)
	}
	// Invalid shell -> 400 invalid-request.
	if code, _, raw := e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/alpha/terminals", map[string]any{"kind": "EXEC", "container": cid(1), "shell": "zsh"}); code != 400 || !strings.Contains(string(raw), "invalid-request") {
		t.Fatalf("bad shell: %d %s", code, raw)
	}
	// Container on GLANCES -> 400 invalid-request.
	if code, _, raw := e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/alpha/terminals", map[string]any{"kind": "GLANCES", "container": cid(1)}); code != 400 || !strings.Contains(string(raw), "invalid-request") {
		t.Fatalf("glances with container: %d %s", code, raw)
	}
	// Unknown node -> 404 unknown-node.
	if code, _, raw := e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/nope/terminals", map[string]any{"kind": "GLANCES"}); code != 404 || !strings.Contains(string(raw), "unknown-node") {
		t.Fatalf("unknown node: %d %s", code, raw)
	}
	// Unknown terminal on GET / DELETE -> 404 unknown-terminal.
	if code, _, raw := e.Call(t, testkit.Admin, "GET", "/nodes/api/terminals/00000000-0000-4000-8000-0000000000ff", nil); code != 404 || !strings.Contains(string(raw), "unknown-terminal") {
		t.Fatalf("unknown terminal GET: %d %s", code, raw)
	}
	if code, _, raw := e.Call(t, testkit.Admin, "DELETE", "/nodes/api/terminals/00000000-0000-4000-8000-0000000000ff", nil); code != 404 || !strings.Contains(string(raw), "unknown-terminal") {
		t.Fatalf("unknown terminal DELETE: %d %s", code, raw)
	}
}

type stubImagePullTokens struct {
	mu           sync.Mutex
	next         int
	commissioned []string
	revoked      []string
	fail         error
}

func (s *stubImagePullTokens) CommissionImagePull(_ context.Context, contextID string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return "", "", s.fail
	}
	s.next++
	id := fmt.Sprintf("tok-%d", s.next)
	s.commissioned = append(s.commissioned, contextID)
	return id, fmt.Sprintf("pull-jwt-%d", s.next), nil
}

func (s *stubImagePullTokens) RevokeToken(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoked = append(s.revoked, id)
	return nil
}

func (s *stubImagePullTokens) snapshot() (commissioned, revoked []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commissioned...), append([]string(nil), s.revoked...)
}

func TestGlancesImagePullTokenLifecycle(t *testing.T) {
	// Guard against ever re-introducing a control-service token source on nodes.Nodes.
	if _, hasTokens := reflect.TypeOf(nodes.Nodes{}).FieldByName("Tokens"); hasTokens {
		t.Fatal("nodes.Nodes must not carry a control-service Tokens field")
	}

	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.abilities = []string{"terminal"}
	alpha.report(t)

	pull := &stubImagePullTokens{}
	e.Nodes.ImagePullTokens = pull
	e.Nodes.Terminals = terminals.NewManager(terminals.Options{
		StartTimeout:        250 * time.Millisecond,
		GlancesStartTimeout: 250 * time.Millisecond,
		Now:                 e.Clock.Now,
	})

	type wantedTerm struct {
		ID        string  `json:"id"`
		Kind      string  `json:"kind"`
		Image     *string `json:"image"`
		Sealed    *string `json:"sealed"`
		SealedFor *string `json:"sealedFor"`
	}

	// Controllable agent responder that captures each WantedTerminal and replies Ready, Error, or stalls.
	var modeMu sync.Mutex
	agentMode := "ready" // "ready" | "error" | "timeout"
	var capturedMu sync.Mutex
	var captured []wantedTerm

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		e.Nodes.Terminals.CloseAll()
		<-done
	})
	go func() {
		defer close(done)
		etag := ""
		seen := map[string]bool{}
		for ctx.Err() == nil {
			req, _ := http.NewRequestWithContext(ctx, "GET", e.URL+wantedPath, nil)
			if etag != "" {
				req.Header.Set("If-None-Match", etag)
				req.Header.Set("Prefer", "wait=1")
			}
			h := alpha.headers(t)
			req.Header.Set(h[0], h[1])
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			raw, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != 200 {
				continue
			}
			etag = res.Header.Get("ETag")
			var wl struct {
				Terminals []wantedTerm `json:"terminals"`
			}
			_ = json.Unmarshal(raw, &wl)
			for _, wt := range wl.Terminals {
				if seen[wt.ID] {
					continue
				}
				seen[wt.ID] = true
				capturedMu.Lock()
				captured = append(captured, wt)
				capturedMu.Unlock()

				modeMu.Lock()
				mode := agentMode
				modeMu.Unlock()
				if mode == "timeout" {
					continue
				}
				go func(id, m string) {
					pr, pw := io.Pipe()
					areq, _ := http.NewRequestWithContext(ctx, "POST", e.URL+"/nodes/api/agent/terminals/"+id, pr)
					ah := alpha.headers(t)
					areq.Header.Set(ah[0], ah[1])
					ares, err := http.DefaultClient.Do(areq)
					if err != nil {
						_ = pw.Close()
						return
					}
					defer ares.Body.Close()
					defer pw.Close()
					if m == "error" {
						_ = terminals.WriteFrame(pw, terminals.FrameError, []byte("simulated pull error"))
						return
					}
					_ = terminals.WriteFrame(pw, terminals.FrameReady, nil)
					for {
						f, err := terminals.ReadFrame(ares.Body)
						if err != nil || f.Kind == terminals.FrameClose {
							return
						}
					}
				}(wt.ID, mode)
			}
		}
	}()

	// 1. Platform registry image on success: commissions image-pull token, seals username "token", revokes on return.
	e.Nodes.GlancesImage = "registry.qits." + testkit.Domain + "/hub/nicolargo/glances:4.5.6-full"
	code, _, raw := e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/alpha/terminals", map[string]any{"kind": "GLANCES"})
	if code != 201 {
		t.Fatalf("POST GLANCES (success) = %d %s", code, raw)
	}
	var opened struct{ ID string }
	_ = json.Unmarshal(raw, &opened)
	commissioned, revoked := pull.snapshot()
	if len(commissioned) != 1 || commissioned[0] != "glances alpha" || len(revoked) != 1 || revoked[0] != "tok-1" {
		t.Fatalf("after success: commissioned=%v revoked=%v", commissioned, revoked)
	}
	capturedMu.Lock()
	wt1 := captured[len(captured)-1]
	capturedMu.Unlock()
	if wt1.Sealed == nil || wt1.SealedFor == nil {
		t.Fatalf("expected sealed login in WantedTerminal, got %+v", wt1)
	}
	cipher, err := base64.StdEncoding.DecodeString(*wt1.Sealed)
	if err != nil {
		t.Fatal(err)
	}
	plain, ok := box.OpenAnonymous(nil, cipher, alpha.public, alpha.private)
	if !ok {
		t.Fatal("could not unseal WantedTerminal login with node's sealing key")
	}
	var doc struct {
		RegistryLogin struct {
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"registryLogin"`
	}
	if err := json.Unmarshal(plain, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.RegistryLogin.Username != "token" || doc.RegistryLogin.Password != "pull-jwt-1" {
		t.Fatalf("unsealed login = %+v, want username=token password=pull-jwt-1", doc.RegistryLogin)
	}
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/terminals/"+opened.ID, nil, nil)

	// 2. Agent FrameError: token must STILL be revoked immediately!
	modeMu.Lock()
	agentMode = "error"
	modeMu.Unlock()
	if code, _, _ := e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/alpha/terminals", map[string]any{"kind": "GLANCES"}); code != 503 {
		t.Fatalf("POST GLANCES (agent error) = %d, want 503", code)
	}
	commissioned, revoked = pull.snapshot()
	if len(commissioned) != 2 || len(revoked) != 2 || revoked[1] != "tok-2" {
		t.Fatalf("after FrameError: commissioned=%v revoked=%v", commissioned, revoked)
	}

	// 3. Agent timeout: token must STILL be revoked immediately, with clear GLANCES timeout message!
	modeMu.Lock()
	agentMode = "timeout"
	modeMu.Unlock()
	if code, _, raw := e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/alpha/terminals", map[string]any{"kind": "GLANCES"}); code != 503 || !strings.Contains(string(raw), "the glances terminal did not start in time: the image may still be loading on the node, try again") {
		t.Fatalf("POST GLANCES (timeout) = %d %s, want 503 with clear glances timeout message", code, raw)
	}
	commissioned, revoked = pull.snapshot()
	if len(commissioned) != 3 || len(revoked) != 3 || revoked[2] != "tok-3" {
		t.Fatalf("after timeout: commissioned=%v revoked=%v", commissioned, revoked)
	}

	// 4. Image outside registry.qits.<domain>/: NO token commissioned at all!
	modeMu.Lock()
	agentMode = "ready"
	modeMu.Unlock()
	e.Nodes.GlancesImage = "docker.io/nicolargo/glances:4.5.6-full"
	code, _, raw = e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/alpha/terminals", map[string]any{"kind": "GLANCES"})
	if code != 201 {
		t.Fatalf("POST GLANCES (external image) = %d %s", code, raw)
	}
	_ = json.Unmarshal(raw, &opened)
	commissioned, revoked = pull.snapshot()
	if len(commissioned) != 3 || len(revoked) != 3 {
		t.Fatalf("external image must not commission a token: commissioned=%v revoked=%v", commissioned, revoked)
	}
	capturedMu.Lock()
	wtExt := captured[len(captured)-1]
	capturedMu.Unlock()
	if wtExt.Sealed != nil || wtExt.SealedFor != nil {
		t.Fatalf("external image must not seal any login, got %+v", wtExt)
	}
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/terminals/"+opened.ID, nil, nil)

	// 5. Commission failure: proceeds without login (in case image is cached locally).
	e.Nodes.GlancesImage = "registry.qits." + testkit.Domain + "/hub/nicolargo/glances:4.5.6-full"
	pull.mu.Lock()
	pull.fail = errors.New("idp down")
	pull.mu.Unlock()
	code, _, raw = e.Call(t, testkit.Admin, "POST", "/nodes/api/nodes/alpha/terminals", map[string]any{"kind": "GLANCES"})
	if code != 201 {
		t.Fatalf("POST GLANCES (idp error fallback) = %d %s", code, raw)
	}
	_ = json.Unmarshal(raw, &opened)
	capturedMu.Lock()
	wtFallback := captured[len(captured)-1]
	capturedMu.Unlock()
	if wtFallback.Sealed != nil {
		t.Fatalf("fallback without token must have nil Sealed, got %+v", wtFallback)
	}
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/terminals/"+opened.ID, nil, nil)
}
