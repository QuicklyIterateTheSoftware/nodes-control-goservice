package terminals

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

func TestCloseNeverLostWhenToAgentFull(t *testing.T) {
	mgr := NewManager(Options{StartTimeout: 5 * time.Second})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/agent/")
		if !mgr.HandleAgentStream(w, r, "node-1", id, nil) {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer mgr.CloseAll()

	releaseReader := make(chan struct{})
	sawClose := make(chan bool, 1)
	agentDone := make(chan struct{})

	connectStalledAgent := func(id string) {
		go func() {
			defer close(agentDone)
			pr, pw := io.Pipe()
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/agent/"+id, pr)
			res, err := srv.Client().Do(req)
			if err != nil {
				_ = pw.Close()
				return
			}
			defer res.Body.Close()
			defer pw.Close()
			_ = WriteFrame(pw, FrameReady, nil)
			// Stall reading from control until the test has completely filled toAgent and called Close!
			<-releaseReader
			gotClose := false
			for {
				f, err := ReadFrame(res.Body)
				if err != nil {
					break
				}
				if f.Kind == FrameClose {
					gotClose = true
					_ = WriteFrame(pw, FrameExit, []byte{0, 0, 0, 0})
					break
				}
			}
			sawClose <- gotClose
		}()
	}

	sh := "sh"
	_, _, err := mgr.Open(t.Context(), OpenRequest{
		ID: "t-full", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindExec,
		Container: &apigen.TerminalContainer{ID: "c1", Name: "app"}, Shell: &sh,
		Wanted: apigen.WantedTerminal{ID: "t-full", Kind: apigen.TerminalKindExec}, CreatedBy: "alice",
	}, func() { connectStalledAgent("t-full") })
	if err != nil {
		t.Fatal(err)
	}

	sess, ok := mgr.Get("t-full")
	if !ok {
		t.Fatal("session missing")
	}

	// Fill sess.toAgent completely while the agent reader is stalled.
	// Also keep sending in a goroutine to saturate the writer + HTTP buffer so toAgent is 100% full.
	writeCtx, cancelWrite := context.WithCancel(t.Context())
	defer cancelWrite()
	writerBlocked := make(chan struct{})
	go func() {
		defer close(writerBlocked)
		payload := bytes.Repeat([]byte("A"), maxFrameData)
		for range 200 {
			if !sess.WriteInput(writeCtx, payload) {
				return
			}
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for len(sess.toAgent) < cap(sess.toAgent) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Call Close while toAgent is completely full!
	if !mgr.Close("t-full", "bob") {
		t.Fatal("Close returned false")
	}
	// Blocked WriteInput must unblock immediately once closing is signalled!
	select {
	case <-writerBlocked:
	case <-time.After(2 * time.Second):
		t.Fatal("WriteInput stayed blocked after Close")
	}

	// Unstall agent reader and prove FrameClose is STILL delivered and session exits cleanly!
	close(releaseReader)
	select {
	case got := <-sawClose:
		if !got {
			t.Fatal("agent did NOT receive FrameClose when toAgent was full")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for agent to receive FrameClose")
	}
	select {
	case <-agentDone:
	case <-time.After(5 * time.Second):
		t.Fatal("agent stream did not terminate cleanly")
	}
}

func TestLargePasteBackpressureZeroLostBytes(t *testing.T) {
	mgr := NewManager(Options{StartTimeout: 5 * time.Second})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/agent/")
		if !mgr.HandleAgentStream(w, r, "node-1", id, nil) {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer mgr.CloseAll()

	// Build a deterministic payload spanning > 200 frames (215 * maxFrameData + 37 bytes),
	// far exceeding toAgent's channel buffer (64).
	const wantFrames = 215
	var want bytes.Buffer
	for i := range wantFrames {
		chunk := bytes.Repeat([]byte{byte('a' + (i % 26))}, maxFrameData)
		binary.BigEndian.PutUint32(chunk[:4], uint32(i))
		want.Write(chunk)
	}
	want.WriteString("TAIL-SENTINEL-0123456789-END")
	wantBytes := want.Bytes()

	var gotMu sync.Mutex
	var got bytes.Buffer
	receivedAll := make(chan struct{})
	agentDone := make(chan struct{})

	connectAgent := func(id string) {
		go func() {
			defer close(agentDone)
			pr, pw := io.Pipe()
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/agent/"+id, pr)
			res, err := srv.Client().Do(req)
			if err != nil {
				_ = pw.Close()
				return
			}
			defer res.Body.Close()
			defer pw.Close()
			_ = WriteFrame(pw, FrameReady, nil)
			for {
				f, err := ReadFrame(res.Body)
				if err != nil {
					return
				}
				switch f.Kind {
				case FrameData:
					gotMu.Lock()
					got.Write(f.Payload)
					done := got.Len() >= len(wantBytes)
					gotMu.Unlock()
					if done {
						close(receivedAll)
						_ = WriteFrame(pw, FrameExit, []byte{0, 0, 0, 0})
						return
					}
				case FrameClose:
					_ = WriteFrame(pw, FrameExit, []byte{0, 0, 0, 0})
					return
				}
			}
		}()
	}

	sh := "sh"
	_, _, err := mgr.Open(t.Context(), OpenRequest{
		ID: "t-paste", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindExec,
		Container: &apigen.TerminalContainer{ID: "c1", Name: "app"}, Shell: &sh,
		Wanted: apigen.WantedTerminal{ID: "t-paste", Kind: apigen.TerminalKindExec}, CreatedBy: "alice",
	}, func() { connectAgent("t-paste") })
	if err != nil {
		t.Fatal(err)
	}
	sess, ok := mgr.Get("t-paste")
	if !ok {
		t.Fatal("session missing")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if !sess.WriteInput(ctx, wantBytes) {
		t.Fatal("WriteInput returned false before paste finished")
	}

	select {
	case <-receivedAll:
	case <-time.After(10 * time.Second):
		gotMu.Lock()
		n := got.Len()
		gotMu.Unlock()
		t.Fatalf("timed out waiting for full paste: received %d / %d bytes", n, len(wantBytes))
	}
	<-agentDone

	gotMu.Lock()
	defer gotMu.Unlock()
	if !bytes.Equal(got.Bytes(), wantBytes) {
		t.Fatalf("paste mismatch: got %d bytes, want %d bytes", got.Len(), len(wantBytes))
	}
}

func TestRapidResizeCoalescesWithoutBlocking(t *testing.T) {
	mgr := NewManager(Options{StartTimeout: 5 * time.Second})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/agent/")
		if !mgr.HandleAgentStream(w, r, "node-1", id, nil) {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer mgr.CloseAll()

	startReading := make(chan struct{})
	finalHit := make(chan struct{})
	var resizesMu sync.Mutex
	var resizes [][2]int
	agentDone := make(chan struct{})

	connectAgent := func(id string) {
		go func() {
			defer close(agentDone)
			pr, pw := io.Pipe()
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/agent/"+id, pr)
			res, err := srv.Client().Do(req)
			if err != nil {
				_ = pw.Close()
				return
			}
			defer res.Body.Close()
			defer pw.Close()
			_ = WriteFrame(pw, FrameReady, nil)
			<-startReading
			for {
				f, err := ReadFrame(res.Body)
				if err != nil {
					return
				}
				switch f.Kind {
				case FrameResize:
					if len(f.Payload) == 4 {
						cols := int(binary.BigEndian.Uint16(f.Payload[0:2]))
						rows := int(binary.BigEndian.Uint16(f.Payload[2:4]))
						resizesMu.Lock()
						resizes = append(resizes, [2]int{cols, rows})
						resizesMu.Unlock()
						if cols == 222 && rows == 77 {
							close(finalHit)
							_ = WriteFrame(pw, FrameExit, []byte{0, 0, 0, 0})
							return
						}
					}
				case FrameClose:
					return
				}
			}
		}()
	}

	sh := "sh"
	_, _, err := mgr.Open(t.Context(), OpenRequest{
		ID: "t-resize", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindExec,
		Container: &apigen.TerminalContainer{ID: "c1", Name: "app"}, Shell: &sh,
		Wanted: apigen.WantedTerminal{ID: "t-resize", Kind: apigen.TerminalKindExec}, CreatedBy: "alice",
	}, func() { connectAgent("t-resize") })
	if err != nil {
		t.Fatal(err)
	}
	sess, ok := mgr.Get("t-resize")
	if !ok {
		t.Fatal("session missing")
	}

	// Send 500 rapid resizes while agent is not reading — must never block and must coalesce.
	for i := range 500 {
		sess.Resize(80+(i%100), 24+(i%40))
	}
	sess.Resize(222, 77)

	close(startReading)
	select {
	case <-finalHit:
	case <-time.After(5 * time.Second):
		resizesMu.Lock()
		got := append([][2]int(nil), resizes...)
		resizesMu.Unlock()
		t.Fatalf("final resize (222,77) not delivered; got %v", got)
	}
	<-agentDone

	resizesMu.Lock()
	defer resizesMu.Unlock()
	if len(resizes) >= 100 {
		t.Errorf("expected 501 rapid resizes to coalesce, got %d separate resize frames", len(resizes))
	}
	last := resizes[len(resizes)-1]
	if last != [2]int{222, 77} {
		t.Errorf("last resize = %v, want [222 77]", last)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type noopSink struct{}

func (noopSink) Write(string) {}
func (noopSink) IsOpen() bool { return true }

func TestTerminalAuditLoggingNeverLogsBytes(t *testing.T) {
	var logBuf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	mgr := NewManager(Options{
		StartTimeout: 5 * time.Second,
		Now:          clock,
		Log:          logger,
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/agent/")
		if !mgr.HandleAgentStream(w, r, "node-1", id, nil) {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer mgr.CloseAll()

	const typedSecret = "TYPED_SECRET_INPUT_12345"
	const shownSecret = "SHOWN_SECRET_OUTPUT_67890"

	gotInput := make(chan struct{}, 2)
	connectAgent := func(id string, exitOnInput bool) chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			pr, pw := io.Pipe()
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/agent/"+id, pr)
			res, err := srv.Client().Do(req)
			if err != nil {
				_ = pw.Close()
				return
			}
			defer res.Body.Close()
			defer pw.Close()
			_ = WriteFrame(pw, FrameReady, nil)
			_ = WriteFrame(pw, FrameData, []byte(shownSecret))
			for {
				f, err := ReadFrame(res.Body)
				if err != nil {
					return
				}
				switch f.Kind {
				case FrameData:
					gotInput <- struct{}{}
					if exitOnInput {
						_ = WriteFrame(pw, FrameExit, []byte{0, 0, 0, 7})
						return
					}
				case FrameClose:
					_ = WriteFrame(pw, FrameExit, []byte{0, 0, 0, 0})
					return
				}
			}
		}()
		return done
	}

	sh := "bash"
	ctr := &apigen.TerminalContainer{ID: "ctr-audit-1", Name: "app"}

	// Session 1: opened by alice, closed via DELETE by bob after 42s.
	var done1 chan struct{}
	_, _, err := mgr.Open(t.Context(), OpenRequest{
		ID: "term-1", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindExec,
		Container: ctr, Shell: &sh,
		Wanted: apigen.WantedTerminal{ID: "term-1", Kind: apigen.TerminalKindExec}, CreatedBy: "alice",
	}, func() { done1 = connectAgent("term-1", false) })
	if err != nil {
		t.Fatal(err)
	}
	h1 := mgr.Attach("term-1", noopSink{}, nil)
	if h1 == nil || !h1.Input(t.Context(), []byte(typedSecret)) {
		t.Fatal("failed to send input to term-1")
	}
	<-gotInput
	advance(42 * time.Second)
	if !mgr.Close("term-1", "bob") {
		t.Fatal("Close term-1 returned false")
	}
	<-done1

	// Session 2: opened by carol, exits naturally with code 7 after 15s.
	var done2 chan struct{}
	_, _, err = mgr.Open(t.Context(), OpenRequest{
		ID: "term-2", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindExec,
		Container: ctr, Shell: &sh,
		Wanted: apigen.WantedTerminal{ID: "term-2", Kind: apigen.TerminalKindExec}, CreatedBy: "carol",
	}, func() { done2 = connectAgent("term-2", true) })
	if err != nil {
		t.Fatal(err)
	}
	h2 := mgr.Attach("term-2", noopSink{}, nil)
	advance(15 * time.Second)
	if h2 == nil || !h2.Input(t.Context(), []byte(typedSecret)) {
		t.Fatal("failed to send input to term-2")
	}
	<-gotInput
	<-done2
	// Wait briefly for HandleAgentStream finish() to emit "terminal closed".
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logBuf.String(), `"term-2"`) || strings.Count(logBuf.String(), `"terminal closed"`) < 2 {
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	rawLogs := logBuf.String()
	// Verify zero terminal bytes ever leaked into logs!
	if strings.Contains(rawLogs, typedSecret) {
		t.Fatalf("typed input secret leaked into logs: %s", rawLogs)
	}
	if strings.Contains(rawLogs, shownSecret) {
		t.Fatalf("terminal output secret leaked into logs: %s", rawLogs)
	}

	// Parse JSON log lines and verify structured audit fields.
	var openedEvents, closedEvents []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(rawLogs), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid json log line %q: %v", line, err)
		}
		switch rec["msg"] {
		case "terminal opened":
			openedEvents = append(openedEvents, rec)
		case "terminal closed":
			closedEvents = append(closedEvents, rec)
		}
	}
	if len(openedEvents) != 2 || len(closedEvents) != 2 {
		t.Fatalf("expected 2 opened and 2 closed audit events, got %d opened and %d closed:\n%s",
			len(openedEvents), len(closedEvents), rawLogs)
	}

	// Verify term-1 opened + closed (by bob, reason="closed", duration=42s).
	if openedEvents[0]["terminal"] != "term-1" || openedEvents[0]["by"] != "alice" ||
		openedEvents[0]["node"] != "alpha" || openedEvents[0]["container"] != "ctr-audit-1" ||
		openedEvents[0]["kind"] != "EXEC" || openedEvents[0]["shell"] != "bash" {
		t.Errorf("unexpected opened[0]: %+v", openedEvents[0])
	}
	if closedEvents[0]["terminal"] != "term-1" || closedEvents[0]["by"] != "alice" ||
		closedEvents[0]["closedBy"] != "bob" || closedEvents[0]["reason"] != "closed" ||
		closedEvents[0]["node"] != "alpha" || closedEvents[0]["container"] != "ctr-audit-1" ||
		closedEvents[0]["kind"] != "EXEC" || closedEvents[0]["duration"] != float64(42*time.Second) {
		t.Errorf("unexpected closed[0]: %+v", closedEvents[0])
	}

	// Verify term-2 opened + closed (natural exit code 7, reason="exited", duration=15s).
	if openedEvents[1]["terminal"] != "term-2" || openedEvents[1]["by"] != "carol" {
		t.Errorf("unexpected opened[1]: %+v", openedEvents[1])
	}
	if closedEvents[1]["terminal"] != "term-2" || closedEvents[1]["by"] != "carol" ||
		closedEvents[1]["closedBy"] != "" || closedEvents[1]["reason"] != "exited" ||
		closedEvents[1]["exitCode"] != float64(7) || closedEvents[1]["duration"] != float64(15*time.Second) {
		t.Errorf("unexpected closed[1]: %+v", closedEvents[1])
	}
}

func TestGlancesStartTimeoutLongerAndClearMessage(t *testing.T) {
	if DefaultGlancesStartTimeout != 2*time.Minute {
		t.Fatalf("DefaultGlancesStartTimeout = %v, want 2m", DefaultGlancesStartTimeout)
	}
	if DefaultGlancesStartTimeout <= DefaultStartTimeout {
		t.Fatalf("DefaultGlancesStartTimeout (%v) must exceed DefaultStartTimeout (%v)", DefaultGlancesStartTimeout, DefaultStartTimeout)
	}

	mgr := NewManager(Options{
		StartTimeout:        80 * time.Millisecond,
		GlancesStartTimeout: 350 * time.Millisecond,
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/agent/")
		if !mgr.HandleAgentStream(w, r, "node-1", id, nil) {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer mgr.CloseAll()

	// 1. GLANCES ready after 180ms (> StartTimeout 80ms, < GlancesStartTimeout 350ms) succeeds!
	agentDone := make(chan struct{})
	_, fresh, err := mgr.Open(t.Context(), OpenRequest{
		ID: "g-slow-ok", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindGlances,
		Wanted: apigen.WantedTerminal{ID: "g-slow-ok", Kind: apigen.TerminalKindGlances}, CreatedBy: "alice",
	}, func() {
		go func() {
			defer close(agentDone)
			pr, pw := io.Pipe()
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/agent/g-slow-ok", pr)
			res, err := srv.Client().Do(req)
			if err != nil {
				_ = pw.Close()
				return
			}
			defer res.Body.Close()
			defer pw.Close()
			time.Sleep(180 * time.Millisecond)
			_ = WriteFrame(pw, FrameReady, nil)
			for {
				f, err := ReadFrame(res.Body)
				if err != nil || f.Kind == FrameClose {
					_ = WriteFrame(pw, FrameExit, []byte{0, 0, 0, 0})
					return
				}
			}
		}()
	})
	if err != nil || !fresh {
		t.Fatalf("GLANCES delayed start failed: fresh=%v err=%v", fresh, err)
	}
	mgr.Close("g-slow-ok", "alice")
	<-agentDone

	// 2. GLANCES timing out past GlancesStartTimeout returns clear, actionable message.
	start := time.Now()
	_, _, err = mgr.Open(t.Context(), OpenRequest{
		ID: "g-timeout", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindGlances,
		Wanted: apigen.WantedTerminal{ID: "g-timeout", Kind: apigen.TerminalKindGlances}, CreatedBy: "alice",
	}, nil)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("GLANCES timeout err = %v, want ErrUnavailable", err)
	}
	const wantMsg = "the glances terminal did not start in time: the image may still be loading on the node, try again"
	if !strings.Contains(err.Error(), wantMsg) {
		t.Fatalf("GLANCES timeout err = %q, want substring %q", err.Error(), wantMsg)
	}
	if elapsed < 250*time.Millisecond {
		t.Fatalf("GLANCES timed out too early after %v (should use GlancesStartTimeout 350ms, not StartTimeout 80ms)", elapsed)
	}

	// 3. EXEC still uses the shorter StartTimeout and standard message.
	sh := "sh"
	start = time.Now()
	_, _, err = mgr.Open(t.Context(), OpenRequest{
		ID: "e-timeout", NodeID: "node-1", NodeName: "alpha", Kind: apigen.TerminalKindExec,
		Container: &apigen.TerminalContainer{ID: "c1", Name: "app"}, Shell: &sh,
		Wanted: apigen.WantedTerminal{ID: "e-timeout", Kind: apigen.TerminalKindExec}, CreatedBy: "alice",
	}, nil)
	elapsed = time.Since(start)
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "the agent did not start the terminal in time") {
		t.Fatalf("EXEC timeout err = %v", err)
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("EXEC timeout took %v, expected ~80ms StartTimeout", elapsed)
	}
}
