package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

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
