package terminals

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

func TestBootSweepReapsOnlyTerminalContainers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := enginetest.New(t)
	d.Load("example:1", enginetest.Image{})
	cli := engine.New(d.Socket)

	if _, _, err := cli.Create(ctx, engine.Spec{Name: "nodes-terminal-glances-old", Image: "example:1", Labels: map[string]string{LabelTerminal: "old-id"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cli.Create(ctx, engine.Spec{Name: "managed-app", Image: "example:1", Labels: map[string]string{"qits.nodes.id": "m1"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cli.Create(ctx, engine.Spec{Name: "foreign-app", Image: "example:1", Labels: map[string]string{"other": "1"}}); err != nil {
		t.Fatal(err)
	}

	r := NewRunner(cli, slog.New(slog.DiscardHandler))
	r.BootSweep(ctx)

	left, err := cli.Containers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Fatalf("expected 2 containers left, got %d: %+v", len(left), left)
	}
	for _, c := range left {
		if c.Labels[LabelTerminal] != "" {
			t.Errorf("terminal container was not reaped: %+v", c)
		}
	}
}

func TestAgentRefusesForeignContainerExecAndRunsGlances(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := enginetest.New(t)
	d.Load("example:1", enginetest.Image{})
	d.Publish("registry.qits.example.org/hub/nicolargo/glances:4.5.6-full", enginetest.Image{})
	cli := engine.New(d.Socket)

	// Start a foreign container.
	fid, _, err := cli.Create(ctx, engine.Spec{Name: "foreign-app", Image: "example:1", Labels: map[string]string{"other": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Start(ctx, fid); err != nil {
		t.Fatal(err)
	}

	// Fake control stream server capturing frames.
	var mu sync.Mutex
	var gotError string
	var gotReady bool
	var gotOutput string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex()
		w.WriteHeader(http.StatusOK)
		_ = rc.Flush()

		id := strings.TrimPrefix(r.URL.Path, "/nodes/api/agent/terminals/")
		for {
			f, err := ReadFrame(r.Body)
			if err != nil {
				return
			}
			switch f.Kind {
			case FrameError:
				mu.Lock()
				gotError = string(f.Payload)
				mu.Unlock()
				return
			case FrameReady:
				mu.Lock()
				gotReady = true
				mu.Unlock()
				if id == "00000000-0000-4000-8000-000000000002" {
					_ = WriteFrame(w, FrameData, []byte("glances-check\nexit 0\n"))
					_ = rc.Flush()
				}
			case FrameData:
				mu.Lock()
				gotOutput += string(f.Payload)
				mu.Unlock()
			case FrameExit:
				return
			}
		}
	}))
	defer srv.Close()

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	c := &control.Client{Base: srv.URL, Audience: "nodes-control.example.org", HTTP: srv.Client(), Now: time.Now, ID: "00000000-0000-4000-8000-000000000001", Key: priv}
	runner := NewRunner(cli, slog.New(slog.DiscardHandler))

	// 1. Foreign container EXEC must be refused by the agent with FrameError.
	sh := "sh"
	runner.Serve(ctx, c, nil, control.WantedTerminal{
		ID: "00000000-0000-4000-8000-000000000001", Kind: control.TerminalKindExec, Container: &fid, Shell: &sh,
	})
	mu.Lock()
	errText := gotError
	mu.Unlock()
	if !strings.Contains(errText, "not managed by the platform") {
		t.Fatalf("expected foreign container refusal, gotError=%q", errText)
	}

	// 2. GLANCES pulls missing image with login, creates container with host pid/net & docker.sock:ro, streams output, and cleans up!
	img := "registry.qits.example.org/hub/nicolargo/glances:4.5.6-full"
	sealed, sealedFor := "sealed-box", "sealed-key"
	var createdSpec enginetest.Config
	d.OnAttach(func(containerID string, cfg enginetest.Config, rw io.ReadWriter) int {
		mu.Lock()
		createdSpec = cfg
		mu.Unlock()
		buf := make([]byte, 128)
		n, _ := rw.Read(buf)
		_, _ = rw.Write(buf[:n])
		return 0
	})
	runner.Serve(ctx, c, func(s, sf *string) (*containers.Login, error) {
		return &containers.Login{Username: "token", Password: "jwt-token"}, nil
	}, control.WantedTerminal{
		ID: "00000000-0000-4000-8000-000000000002", Kind: control.TerminalKindGlances, Image: &img, Sealed: &sealed, SealedFor: &sealedFor,
	})
	mu.Lock()
	ready, outText, spec := gotReady, gotOutput, createdSpec
	mu.Unlock()
	if !ready || !strings.Contains(outText, "glances-check") {
		t.Fatalf("glances failed: ready=%v output=%q", ready, outText)
	}
	login, pulled := d.PulledWith(img)
	if !pulled || login.Username != "token" || login.Password != "jwt-token" {
		t.Fatalf("glances pull login = %+v, pulled=%v", login, pulled)
	}
	if spec.HostConfig.PidMode != "host" || spec.HostConfig.NetworkMode != "host" || !spec.HostConfig.AutoRemove ||
		spec.Labels[LabelTerminal] == "" || spec.Labels["qits.nodes.id"] != "" {
		t.Fatalf("unexpected glances container spec: %+v", spec)
	}
	// Glances container must be removed after exit.
	remaining, _ := cli.Containers(ctx, LabelTerminal)
	if len(remaining) != 0 {
		t.Fatalf("glances container leaked: %+v", remaining)
	}
}

func TestExecCloseNudgesCtrlCThenCtrlD(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := enginetest.New(t)
	d.Load("example:1", enginetest.Image{})
	cli := engine.New(d.Socket)

	cid, _, err := cli.Create(ctx, engine.Spec{
		Name: "managed-app", Image: "example:1", Labels: map[string]string{"qits.nodes.id": "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Start(ctx, cid); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var chunks [][]byte
	var sawEOF bool
	d.OnExec(func(_ string, _, _ []string, rw io.ReadWriter) int {
		buf := make([]byte, 32)
		for {
			n, err := rw.Read(buf)
			if n > 0 {
				cp := append([]byte(nil), buf[:n]...)
				mu.Lock()
				chunks = append(chunks, cp)
				mu.Unlock()
			}
			if err != nil {
				mu.Lock()
				sawEOF = true
				mu.Unlock()
				return 0
			}
		}
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex()
		w.WriteHeader(http.StatusOK)
		_ = rc.Flush()
		for {
			f, err := ReadFrame(r.Body)
			if err != nil {
				return
			}
			if f.Kind == FrameReady {
				_ = WriteFrame(w, FrameClose, nil)
				_ = rc.Flush()
			}
			if f.Kind == FrameExit {
				return
			}
		}
	}))
	defer srv.Close()

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	c := &control.Client{Base: srv.URL, Audience: "nodes-control.example.org", HTTP: srv.Client(), Now: time.Now, ID: "00000000-0000-4000-8000-000000000001", Key: priv}
	runner := NewRunner(cli, slog.New(slog.DiscardHandler))
	runner.execCloseWait = 25 * time.Millisecond

	sh := "sh"
	runner.Serve(ctx, c, nil, control.WantedTerminal{
		ID: "00000000-0000-4000-8000-000000000010", Kind: control.TerminalKindExec, Container: &cid, Shell: &sh,
	})

	mu.Lock()
	defer mu.Unlock()
	if !sawEOF {
		t.Fatal("expected PTY socket to close with EOF after Ctrl-C and Ctrl-D")
	}
	if len(chunks) != 2 || len(chunks[0]) != 1 || chunks[0][0] != 0x03 || len(chunks[1]) != 1 || chunks[1][0] != 0x04 {
		t.Fatalf("expected separate writes [0x03] then [0x04], got %x", chunks)
	}
}

func TestExecCloseSkipsCtrlDWhenProcessExitsOnCtrlC(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := enginetest.New(t)
	d.Load("example:1", enginetest.Image{})
	cli := engine.New(d.Socket)

	cid, _, err := cli.Create(ctx, engine.Spec{
		Name: "managed-app", Image: "example:1", Labels: map[string]string{"qits.nodes.id": "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Start(ctx, cid); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var received []byte
	d.OnExec(func(_ string, _, _ []string, rw io.ReadWriter) int {
		buf := make([]byte, 32)
		for {
			n, err := rw.Read(buf)
			if n > 0 {
				mu.Lock()
				received = append(received, buf[:n]...)
				mu.Unlock()
				if buf[0] == 0x03 {
					// Simulate process exiting immediately upon SIGINT!
					return 130
				}
			}
			if err != nil {
				return 0
			}
		}
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex()
		w.WriteHeader(http.StatusOK)
		_ = rc.Flush()
		for {
			f, err := ReadFrame(r.Body)
			if err != nil {
				return
			}
			if f.Kind == FrameReady {
				_ = WriteFrame(w, FrameClose, nil)
				_ = rc.Flush()
			}
			if f.Kind == FrameExit {
				return
			}
		}
	}))
	defer srv.Close()

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	c := &control.Client{Base: srv.URL, Audience: "nodes-control.example.org", HTTP: srv.Client(), Now: time.Now, ID: "00000000-0000-4000-8000-000000000001", Key: priv}
	runner := NewRunner(cli, slog.New(slog.DiscardHandler))
	// Long pause proves Serve wakes immediately on ptyDone rather than waiting out the timer!
	runner.execCloseWait = 2 * time.Second

	start := time.Now()
	sh := "sh"
	runner.Serve(ctx, c, nil, control.WantedTerminal{
		ID: "00000000-0000-4000-8000-000000000011", Kind: control.TerminalKindExec, Container: &cid, Shell: &sh,
	})
	elapsed := time.Since(start)

	if elapsed > 500*time.Millisecond {
		t.Fatalf("Serve took %v; should have woken immediately when PTY exited after Ctrl-C", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 || received[0] != 0x03 {
		t.Fatalf("expected only [0x03] without 0x04, got %x", received)
	}
}

// blockingPTY simulates a container PTY whose foreground program never reads stdin:
// every Write blocks until SetWriteDeadline expires or Close is called, while also
// failing the test if two goroutines ever call Write concurrently.
type blockingPTY struct {
	t *testing.T

	mu            sync.Mutex
	closed        bool
	closedCh      chan struct{}
	deadline      time.Time
	deadlineCh    chan struct{}
	writing       bool
	writesStarted atomic.Int32
	firstWriteCh  chan struct{}
	firstOnce     sync.Once
}

func newBlockingPTY(t *testing.T) *blockingPTY {
	t.Helper()
	return &blockingPTY{
		t:            t,
		closedCh:     make(chan struct{}),
		deadlineCh:   make(chan struct{}),
		firstWriteCh: make(chan struct{}),
	}
}

func (b *blockingPTY) Read([]byte) (int, error) {
	<-b.closedCh
	return 0, io.EOF
}

func (b *blockingPTY) Write([]byte) (int, error) {
	b.mu.Lock()
	if b.writing {
		b.mu.Unlock()
		b.t.Errorf("concurrent pty.Write detected")
		return 0, io.ErrShortWrite
	}
	if b.closed {
		b.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	b.writing = true
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		b.writing = false
		b.mu.Unlock()
	}()

	b.writesStarted.Add(1)
	b.firstOnce.Do(func() { close(b.firstWriteCh) })

	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		dl := b.deadline
		dlCh := b.deadlineCh
		b.mu.Unlock()

		var timer *time.Timer
		var timerC <-chan time.Time
		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(rem)
			timerC = timer.C
		}

		select {
		case <-b.closedCh:
			if timer != nil {
				timer.Stop()
			}
			return 0, io.ErrClosedPipe
		case <-dlCh:
			if timer != nil {
				timer.Stop()
			}
		case <-timerC:
			return 0, os.ErrDeadlineExceeded
		}
	}
}

func (b *blockingPTY) SetWriteDeadline(t time.Time) error {
	b.mu.Lock()
	b.deadline = t
	close(b.deadlineCh)
	b.deadlineCh = make(chan struct{})
	b.mu.Unlock()
	return nil
}

func (b *blockingPTY) Resize(context.Context, int, int) error { return nil }
func (b *blockingPTY) ExitCode(context.Context) (int, error) { return 0, nil }

func (b *blockingPTY) Close() error {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.closedCh)
	}
	b.mu.Unlock()
	return nil
}

func (b *blockingPTY) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func TestBlockedPTYWriteDoesNotPreventClose(t *testing.T) {
	t.Run("moderate paste then FrameClose", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		pty := newBlockingPTY(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			_ = rc.EnableFullDuplex()
			w.WriteHeader(http.StatusOK)
			_ = rc.Flush()
			for {
				f, err := ReadFrame(r.Body)
				if err != nil {
					return
				}
				if f.Kind == FrameReady {
					chunk := bytes.Repeat([]byte("x"), 4096)
					for range 16 {
						_ = WriteFrame(w, FrameData, chunk)
					}
					_ = rc.Flush()
					// Wait until pty.Write is actively blocked on the first chunk, then send FrameClose.
					<-pty.firstWriteCh
					_ = WriteFrame(w, FrameClose, nil)
					_ = rc.Flush()
				}
				if f.Kind == FrameExit {
					return
				}
			}
		}))
		defer srv.Close()

		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		c := &control.Client{Base: srv.URL, Audience: "nodes-control.example.org", HTTP: srv.Client(), Now: time.Now, ID: "00000000-0000-4000-8000-000000000001", Key: priv}
		runner := NewRunner(nil, slog.New(slog.DiscardHandler))
		runner.execCloseWait = 20 * time.Millisecond
		runner.startHook = func(context.Context, func(*string, *string) (*containers.Login, error), control.WantedTerminal) (ptyStream, func(), error) {
			return pty, func() {}, nil
		}

		sh := "sh"
		cid := "ctr-blocked-1"
		start := time.Now()
		runner.Serve(ctx, c, nil, control.WantedTerminal{
			ID: "00000000-0000-4000-8000-000000000020", Kind: control.TerminalKindExec, Container: &cid, Shell: &sh,
		})
		elapsed := time.Since(start)

		if !pty.isClosed() {
			t.Fatal("expected pty.Close() to be called")
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("Serve took %v; expected prompt return (< 1.5s)", elapsed)
		}
	})

	t.Run("saturated ptyIn then control stream closes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		pty := newBlockingPTY(t)
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			w.WriteHeader(http.StatusOK)
			_ = rc.Flush()
			for {
				f, err := ReadFrame(r.Body)
				if err != nil {
					return
				}
				if f.Kind == FrameReady {
					// Send well over ptyInputQueueSize (64) frames so ptyIn completely saturates
					// and readControl blocks trying to enqueue FrameData, then drop the stream!
					chunk := bytes.Repeat([]byte("y"), 1024)
					for range ptyInputQueueSize + 32 {
						if err := WriteFrame(w, FrameData, chunk); err != nil {
							return
						}
					}
					_ = rc.Flush()
					<-pty.firstWriteCh
					// Give readControl a moment to fill ptyIn and block on enqueue, then return
					// from the HTTP/2 handler so Go resets the stream (simulating control DELETE
					// timing out a wedged write).
					time.Sleep(50 * time.Millisecond)
					return
				}
			}
		}))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		defer srv.Close()

		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		c := &control.Client{Base: srv.URL, Audience: "nodes-control.example.org", HTTP: srv.Client(), Now: time.Now, ID: "00000000-0000-4000-8000-000000000001", Key: priv}
		runner := NewRunner(nil, slog.New(slog.DiscardHandler))
		runner.execCloseWait = 20 * time.Millisecond
		runner.blockedPingInterval = 50 * time.Millisecond
		runner.startHook = func(context.Context, func(*string, *string) (*containers.Login, error), control.WantedTerminal) (ptyStream, func(), error) {
			return pty, func() {}, nil
		}

		sh := "sh"
		cid := "ctr-blocked-2"
		start := time.Now()
		runner.Serve(ctx, c, nil, control.WantedTerminal{
			ID: "00000000-0000-4000-8000-000000000021", Kind: control.TerminalKindExec, Container: &cid, Shell: &sh,
		})
		elapsed := time.Since(start)

		if !pty.isClosed() {
			t.Fatal("expected pty.Close() to be called after saturated stream closed")
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("Serve took %v; expected prompt return (< 1.5s)", elapsed)
		}
	})
}

func TestExecCloseCompletesNudgeWhenSendFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := enginetest.New(t)
	d.Load("example:1", enginetest.Image{})
	cli := engine.New(d.Socket)

	cid, _, err := cli.Create(ctx, engine.Spec{
		Name: "managed-app", Image: "example:1", Labels: map[string]string{"qits.nodes.id": "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Start(ctx, cid); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var chunks [][]byte
	var sawEOF bool
	d.OnExec(func(_ string, _, _ []string, rw io.ReadWriter) int {
		buf := make([]byte, 32)
		for {
			n, err := rw.Read(buf)
			if n > 0 {
				cp := append([]byte(nil), buf[:n]...)
				mu.Lock()
				chunks = append(chunks, cp)
				mu.Unlock()
				// Echo Ctrl-C back onto the PTY just like a real Linux TTY does.
				// Because the control stream is already gone, Serve's send(FrameData, ...)
				// fails on this echo; Serve must keep draining pty.Read instead of closing
				// ptyDone prematurely so nudgeExecClose still delivers Ctrl-D.
				if cp[0] == 0x03 {
					_, _ = rw.Write([]byte("^C\r\n"))
				}
			}
			if err != nil {
				mu.Lock()
				sawEOF = true
				mu.Unlock()
				return 0
			}
		}
	})

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		w.WriteHeader(http.StatusOK)
		_ = rc.Flush()
		f, err := ReadFrame(r.Body)
		if err != nil || f.Kind != FrameReady {
			return
		}
		// Drop the HTTP/2 stream immediately without sending FrameClose so the
		// outbound control link is broken before the Ctrl-C echo arrives.
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	c := &control.Client{Base: srv.URL, Audience: "nodes-control.example.org", HTTP: srv.Client(), Now: time.Now, ID: "00000000-0000-4000-8000-000000000001", Key: priv}
	runner := NewRunner(cli, slog.New(slog.DiscardHandler))
	runner.execCloseWait = 40 * time.Millisecond

	sh := "sh"
	runner.Serve(ctx, c, nil, control.WantedTerminal{
		ID: "00000000-0000-4000-8000-000000000030", Kind: control.TerminalKindExec, Container: &cid, Shell: &sh,
	})

	mu.Lock()
	defer mu.Unlock()
	if !sawEOF {
		t.Fatal("expected PTY socket to close with EOF after Ctrl-C and Ctrl-D")
	}
	if len(chunks) != 2 || len(chunks[0]) != 1 || chunks[0][0] != 0x03 || len(chunks[1]) != 1 || chunks[1][0] != 0x04 {
		t.Fatalf("expected separate writes [0x03] then [0x04], got %x", chunks)
	}
}

func TestServeReturnsPromptlyOnCtxCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pty := newBlockingPTY(t)
	readyCh := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		w.WriteHeader(http.StatusOK)
		_ = rc.Flush()
		f, err := ReadFrame(r.Body)
		if err != nil || f.Kind != FrameReady {
			return
		}
		close(readyCh)
		// Keep the HTTP/2 stream open until the agent cancels its context.
		<-r.Context().Done()
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	c := &control.Client{Base: srv.URL, Audience: "nodes-control.example.org", HTTP: srv.Client(), Now: time.Now, ID: "00000000-0000-4000-8000-000000000001", Key: priv}
	runner := NewRunner(nil, slog.New(slog.DiscardHandler))
	runner.execCloseWait = 20 * time.Millisecond
	runner.startHook = func(context.Context, func(*string, *string) (*containers.Login, error), control.WantedTerminal) (ptyStream, func(), error) {
		return pty, func() {}, nil
	}

	done := make(chan struct{})
	sh := "sh"
	cid := "ctr-cancel-1"
	go func() {
		defer close(done)
		runner.Serve(ctx, c, nil, control.WantedTerminal{
			ID: "00000000-0000-4000-8000-000000000031", Kind: control.TerminalKindExec, Container: &cid, Shell: &sh,
		})
	}()

	select {
	case <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for FrameReady")
	}

	start := time.Now()
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return within 2s after ctx cancel")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Serve took %v after ctx cancel; expected < 2s", elapsed)
	}
	if !pty.isClosed() {
		t.Fatal("expected pty.Close() to be called on ctx cancel")
	}
}
