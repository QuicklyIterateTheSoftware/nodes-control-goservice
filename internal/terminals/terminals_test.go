package terminals

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

func TestFrameRoundTripAndBounds(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, FrameReady, nil); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameData, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameResize, EncodeResize(120, 40)); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameExit, []byte{0, 0, 0, 42}); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameData, make([]byte, MaxPayload+1)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized write: got %v, want ErrFrameTooLarge", err)
	}

	f1, err := ReadFrame(&buf)
	if err != nil || f1.Kind != FrameReady || len(f1.Payload) != 0 {
		t.Fatalf("f1 = %+v, %v", f1, err)
	}
	f2, err := ReadFrame(&buf)
	if err != nil || f2.Kind != FrameData || string(f2.Payload) != "hello" {
		t.Fatalf("f2 = %+v, %v", f2, err)
	}
	f3, err := ReadFrame(&buf)
	if err != nil || f3.Kind != FrameResize || len(f3.Payload) != 4 {
		t.Fatalf("f3 = %+v, %v", f3, err)
	}
	f4, err := ReadFrame(&buf)
	code, ok := DecodeExit(f4.Payload)
	if err != nil || f4.Kind != FrameExit || !ok || code != 42 {
		t.Fatalf("f4 = %+v, code=%d, ok=%v, err=%v", f4, code, ok, err)
	}
}

func TestSplitUTF8AndScrollbackTrim(t *testing.T) {
	// Euro sign is 3 bytes: E2 82 AC. Split across two reads.
	euro := []byte("€")
	chunk1, rest := splitUTF8(append([]byte("hi"), euro[:2]...))
	if chunk1 != "hi" || !bytes.Equal(rest, euro[:2]) {
		t.Fatalf("chunk1=%q rest=%x", chunk1, rest)
	}
	chunk2, rest2 := splitUTF8(append(rest, euro[2]))
	if chunk2 != "€" || len(rest2) != 0 {
		t.Fatalf("chunk2=%q rest2=%x", chunk2, rest2)
	}
	// Invalid byte becomes U+FFFD.
	chunk3, _ := splitUTF8([]byte{'a', 0xff, 'b'})
	if chunk3 != "a\uFFFDb" {
		t.Fatalf("chunk3=%q", chunk3)
	}
	// trimToRuneStart skips leading continuation bytes.
	b := []byte("€abc")
	trimmed := trimToRuneStart(b[1:])
	if string(trimmed) != "abc" {
		t.Fatalf("trimmed=%q, want abc", string(trimmed))
	}
}

func TestOriginAllowed(t *testing.T) {
	cases := []struct {
		origin string
		host   string
		domain string
		want   bool
	}{
		{"", "nodes.example.org", "example.org", true},
		{"https://nodes.example.org", "nodes.example.org", "example.org", true},
		{"https://qits.example.org", "nodes.example.org", "example.org", true},
		{"https://app.qits.example.org", "nodes.example.org", "example.org", true},
		{"https://public.qits.example.org", "nodes.example.org", "example.org", false},
		{"https://a.b.qits.example.org", "nodes.example.org", "example.org", false},
		{"http://qits.example.org", "nodes.example.org", "example.org", false},
		{"https://qits.example.org:8443", "nodes.example.org", "example.org", false},
		{"https://evil.example.com", "nodes.example.org", "example.org", false},
		{"http://localhost:4200", "nodes.example.org", "example.org", true},
		{"http://127.0.0.1:4200", "nodes.example.org", "example.org", true},
		{"https://nodes.example.org", "nodes.example.org:443", "example.org", true},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("GET", "https://"+tc.host+"/nodes/api/terminals/1", nil)
		r.Host = tc.host
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if got := OriginAllowed(r, tc.domain); got != tc.want {
			t.Errorf("OriginAllowed(%q, host=%q, domain=%q) = %v, want %v", tc.origin, tc.host, tc.domain, got, tc.want)
		}
	}
}

func TestManagerLifecycleScrollbackLimitsAndReap(t *testing.T) {
	now := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	mgr := NewManager(Options{
		MaxPerNode:      2,
		MaxGlobal:       4,
		ScrollbackBytes: 64,
		IdleTimeout:     15 * time.Minute,
		LingerTimeout:   30 * time.Second,
		StartTimeout:    5 * time.Second,
		Now:             clock,
	})
	defer mgr.CloseAll()

	// Test server hosting both the agent stream endpoint and the browser WS endpoint.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := strings.CutPrefix(r.URL.Path, "/agent/"); ok {
			if !mgr.HandleAgentStream(w, r, "node-1", id, nil) {
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}
		if id, ok := strings.CutPrefix(r.URL.Path, "/ws/"); ok {
			mgr.ServeWebSocket(w, r, id, "example.org")
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	// Simulate an agent that echoes input until FrameClose or "bye".
	connectAgent := func(id string) chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			pr, pw := io.Pipe()
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/agent/"+id, pr)
			res, err := srv.Client().Do(req)
			if err != nil {
				_ = pw.Close()
				return
			}
			defer res.Body.Close()
			defer pw.Close()
			_ = WriteFrame(pw, FrameReady, nil)
			_ = WriteFrame(pw, FrameData, []byte("banner\r\n"))
			for {
				f, err := ReadFrame(res.Body)
				if err != nil {
					return
				}
				switch f.Kind {
				case FrameData:
					if strings.Contains(string(f.Payload), "bye") {
						_ = WriteFrame(pw, FrameExit, []byte{0, 0, 0, 9})
						return
					}
					_ = WriteFrame(pw, FrameData, f.Payload)
				case FrameClose:
					_ = WriteFrame(pw, FrameExit, []byte{0, 0, 0, 0})
					return
				}
			}
		}()
		return done
	}

	sh := "sh"
	ctr := &apigen.TerminalContainer{ID: "c1", Name: "app"}
	var agentDone chan struct{}
	term, fresh, err := mgr.Open(context.Background(), OpenRequest{
		ID: "t1", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindExec, Container: ctr, Shell: &sh,
		Wanted: apigen.WantedTerminal{ID: "t1", Kind: apigen.TerminalKindExec}, CreatedBy: "alice",
	}, func() {
		agentDone = connectAgent("t1")
	})
	if err != nil || !fresh || term.ID != "t1" {
		t.Fatalf("Open t1: %+v, fresh=%v, err=%v", term, fresh, err)
	}

	// Open a GLANCES terminal and verify singleton returns fresh=false.
	var gDone chan struct{}
	g1, gFresh, err := mgr.Open(context.Background(), OpenRequest{
		ID: "g1", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindGlances,
		Wanted: apigen.WantedTerminal{ID: "g1", Kind: apigen.TerminalKindGlances}, CreatedBy: "alice",
	}, func() {
		gDone = connectAgent("g1")
	})
	if err != nil || !gFresh || g1.ID != "g1" {
		t.Fatalf("Open g1: %+v, fresh=%v, err=%v", g1, gFresh, err)
	}
	g2, gFresh2, err := mgr.Open(context.Background(), OpenRequest{
		ID: "g2", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindGlances,
		Wanted: apigen.WantedTerminal{ID: "g2", Kind: apigen.TerminalKindGlances}, CreatedBy: "bob",
	}, nil)
	if err != nil || gFresh2 || g2.ID != "g1" {
		t.Fatalf("singleton GLANCES: %+v, fresh=%v, err=%v", g2, gFresh2, err)
	}

	// Third terminal on node-1 hits MaxPerNode=2.
	_, _, err = mgr.Open(context.Background(), OpenRequest{
		ID: "t3", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindExec, Container: ctr, Shell: &sh,
		Wanted: apigen.WantedTerminal{ID: "t3", Kind: apigen.TerminalKindExec}, CreatedBy: "alice",
	}, nil)
	if !errors.Is(err, ErrLimitReached) {
		t.Fatalf("expected ErrLimitReached, got %v", err)
	}

	// Connect two WebSocket clients to t1, verify scrollback replay and exit message.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/t1"
	wsOpts := &websocket.DialOptions{
		Subprotocols: []string{auth.WebSocketBearerMarker},
		HTTPHeader:   http.Header{"Origin": {"https://qits.example.org"}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c1, _, err := websocket.Dial(ctx, wsURL, wsOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.CloseNow()
	_, msg, err := c1.Read(ctx)
	if err != nil || string(msg) != "banner\r\n" {
		t.Fatalf("c1 replay = %q, %v", string(msg), err)
	}
	// Send input -> echoed back.
	if err := c1.Write(ctx, websocket.MessageText, []byte(`{"type":"data","data":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	_, msg, err = c1.Read(ctx)
	if err != nil || string(msg) != "ping" {
		t.Fatalf("c1 echo = %q, %v", string(msg), err)
	}
	// Second client attaches and gets scrollback ("banner\r\nping").
	c2, _, err := websocket.Dial(ctx, wsURL, wsOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.CloseNow()
	_, msg2, err := c2.Read(ctx)
	if err != nil || string(msg2) != "banner\r\nping" {
		t.Fatalf("c2 replay = %q, %v", string(msg2), err)
	}
	if s, ok := mgr.Get("t1"); !ok || s.View().AttachedClients != 2 {
		t.Fatalf("attachedClients = %d, want 2", s.View().AttachedClients)
	}

	// Send "bye" -> agent sends Exit(9) -> both WS clients see exit banner and close 1000.
	if err := c1.Write(ctx, websocket.MessageText, []byte(`{"type":"data","data":"bye"}`)); err != nil {
		t.Fatal(err)
	}
	_, exitMsg, err := c1.Read(ctx)
	if err != nil || !strings.Contains(string(exitMsg), "[terminal exited (code 9)]") {
		t.Fatalf("exitMsg = %q, %v", string(exitMsg), err)
	}
	_, _, closeErr := c1.Read(ctx)
	if websocket.CloseStatus(closeErr) != websocket.StatusNormalClosure {
		t.Fatalf("close status = %v, want 1000", websocket.CloseStatus(closeErr))
	}
	<-agentDone

	// Unknown terminal WS receives "[this terminal is no longer running]" and closes 1000.
	unknownWS, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/missing", wsOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer unknownWS.CloseNow()
	_, umsg, err := unknownWS.Read(ctx)
	if err != nil || !strings.Contains(string(umsg), "[this terminal is no longer running]") {
		t.Fatalf("unknownWS msg = %q, %v", string(umsg), err)
	}

	// Linger reap closes unattached g1 after 30s.
	advance(31 * time.Second)
	mgr.Reap(clock())
	if _, ok := mgr.Get("g1"); ok {
		t.Fatalf("g1 should have been reaped after linger timeout")
	}
	<-gDone
}
