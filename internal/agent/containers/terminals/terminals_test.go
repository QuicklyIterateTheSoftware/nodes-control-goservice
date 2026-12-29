package terminals

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
