package terminals

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	// LabelTerminal marks ephemeral terminal helper containers (such as glances) so boot sweep
	// cleans them up and runner/services/cleanup ignore them.
	LabelTerminal = "qits.nodes.terminal"

	labelID           = "qits.nodes.id"
	labelMirror       = "qits.nodes.mirror"
	labelRunnerMirror = "qits.system.runner.mirror"
	labelRelay        = "qits.nodes.relay"
	labelApplication  = "qits.platform.deployments.application"

	glancesMemory        = 256 << 20
	pingInterval         = 20 * time.Second
	cleanupTimeout       = 15 * time.Second
	execCloseStepWait    = 150 * time.Millisecond
	execCloseWriteExpiry = 100 * time.Millisecond
)

// Options configure the agent terminal runner.
type Options struct {
	Docker *engine.Client
}

// New constructs a containers.Terminals handler for containers.Join.
func New(o Options) func(*containers.Process) containers.Terminals {
	return func(p *containers.Process) containers.Terminals {
		return NewRunner(o.Docker, p.Log())
	}
}

// Runner executes terminal sessions against the local Docker Engine.
type Runner struct {
	docker        *engine.Client
	log           *slog.Logger
	execCloseWait time.Duration // pause between SIGINT, EOF, and close on EXEC; defaults to execCloseStepWait

	mu     sync.Mutex
	active map[string]struct{}
}

// NewRunner creates a Runner backed by docker.
func NewRunner(docker *engine.Client, log *slog.Logger) *Runner {
	if docker == nil {
		docker = &engine.Client{}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Runner{docker: docker, log: log, active: map[string]struct{}{}}
}

// BootSweep removes any leftover ephemeral terminal containers from a previous run.
func (r *Runner) BootSweep(ctx context.Context) {
	list, err := r.docker.Containers(ctx, LabelTerminal)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Warn("terminal boot sweep skipped: docker unavailable", "error", err)
		}
		return
	}
	for _, c := range list {
		if err := r.docker.Remove(ctx, c.ID, engine.Removal{Force: true, AnonymousVolumes: true}); err != nil && !engine.IsNotFound(err) {
			r.log.Warn("could not remove leftover terminal container", "container", c.ID, "error", err)
		}
	}
	if len(list) > 0 {
		r.log.Info("reaped leftover terminal containers", "count", len(list))
	}
}

// Serve runs one WantedTerminal over an outbound stream opened via client.
// Duplicate calls for an already active terminal ID are ignored.
func (r *Runner) Serve(ctx context.Context, client *control.Client, openLogin func(sealed, sealedFor *string) (*containers.Login, error), w control.WantedTerminal) {
	r.mu.Lock()
	if _, dup := r.active[w.ID]; dup {
		r.mu.Unlock()
		return
	}
	r.active[w.ID] = struct{}{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.active, w.ID)
		r.mu.Unlock()
	}()

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var pw *io.PipeWriter
	body := func() io.Reader {
		if pw != nil {
			_ = pw.Close()
		}
		var pr *io.PipeReader
		pr, pw = io.Pipe()
		return pr
	}

	res, err := client.OpenTerminal(streamCtx, w.ID, body)
	if err != nil {
		if pw != nil {
			_ = pw.Close()
		}
		if ctx.Err() == nil {
			r.log.Warn("could not open terminal stream to control service", "terminal", w.ID, "error", err)
		}
		return
	}
	defer res.Body.Close()
	defer pw.Close()

	var writeMu sync.Mutex
	send := func(kind byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return WriteFrame(pw, kind, payload)
	}

	pty, cleanup, err := r.startPTY(streamCtx, openLogin, w)
	if err != nil {
		_ = send(FrameError, []byte(err.Error()))
		_ = pw.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return
	}
	defer cleanup()
	defer pty.Close()

	if err := send(FrameReady, nil); err != nil {
		return
	}

	// Keepalive pings keep relayed TCP connections alive past forwardIdle.
	pingStop := make(chan struct{})
	defer close(pingStop)
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pingStop:
				return
			case <-streamCtx.Done():
				return
			case <-ticker.C:
				if err := send(FramePing, nil); err != nil {
					return
				}
			}
		}
	}()

	// Control -> PTY goroutine.
	ptyDone := make(chan struct{})
	ctrlDone := make(chan struct{})
	go func() {
		defer close(ctrlDone)
		for {
			frame, err := ReadFrame(res.Body)
			if err != nil {
				r.closePTY(w.Kind, pty, ptyDone)
				cancel()
				return
			}
			switch frame.Kind {
			case FrameData:
				if len(frame.Payload) > 0 {
					_, _ = pty.Write(frame.Payload)
				}
			case FrameResize:
				if cols, rows, ok := DecodeResize(frame.Payload); ok {
					rctx, rcancel := context.WithTimeout(streamCtx, 5*time.Second)
					_ = pty.Resize(rctx, cols, rows)
					rcancel()
				}
			case FrameClose:
				r.closePTY(w.Kind, pty, ptyDone)
				cancel()
				return
			case FramePing:
			}
		}
	}()

	// PTY -> Control loop.
	buf := make([]byte, 16<<10)
	for {
		n, err := pty.Read(buf)
		if n > 0 {
			if werr := send(FrameData, buf[:n]); werr != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	close(ptyDone)

	exitCtx, exitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	code, _ := pty.ExitCode(exitCtx)
	exitCancel()
	_ = send(FrameExit, EncodeExit(code))
	_ = pw.Close()
	<-ctrlDone
}

// closePTY ends the PTY session on control close or stream drop. For EXEC sessions whose PTY is
// still open, it nudges canonical-mode foreground commands and shells with Ctrl-C then Ctrl-D
// before closing the hijacked Docker socket; GLANCES containers are force-removed by cleanup().
func (r *Runner) closePTY(kind string, pty *engine.PTYStream, ptyDone <-chan struct{}) {
	if kind == control.TerminalKindExec {
		r.nudgeExecClose(pty, ptyDone)
	}
	_ = pty.Close()
}

func (r *Runner) nudgeExecClose(pty *engine.PTYStream, ptyDone <-chan struct{}) {
	select {
	case <-ptyDone:
		return
	default:
	}
	wait := r.execCloseWait
	if wait <= 0 {
		wait = execCloseStepWait
	}
	// 1. Send Ctrl-C (SIGINT) to interrupt any canonical-mode foreground command (e.g. sleep 600).
	_ = pty.SetWriteDeadline(time.Now().Add(execCloseWriteExpiry))
	if _, err := pty.Write([]byte{0x03}); err != nil {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ptyDone:
		return
	case <-timer.C:
	}
	// 2. Send Ctrl-D (EOF) in a separate write after the pause (Linux termios flushes the input
	// queue on SIGINT) so an idle shell exits cleanly.
	_ = pty.SetWriteDeadline(time.Now().Add(execCloseWriteExpiry))
	if _, err := pty.Write([]byte{0x04}); err != nil {
		return
	}
	timer.Reset(wait)
	select {
	case <-ptyDone:
		return
	case <-timer.C:
	}
}

func (r *Runner) startPTY(ctx context.Context, openLogin func(sealed, sealedFor *string) (*containers.Login, error), w control.WantedTerminal) (*engine.PTYStream, func(), error) {
	switch w.Kind {
	case control.TerminalKindExec:
		return r.startExec(ctx, w)
	case control.TerminalKindGlances:
		return r.startGlances(ctx, openLogin, w)
	default:
		return nil, func() {}, fmt.Errorf("unsupported terminal kind %q", w.Kind)
	}
}

func (r *Runner) startExec(ctx context.Context, w control.WantedTerminal) (*engine.PTYStream, func(), error) {
	shell := "sh"
	if w.Shell != nil && *w.Shell != "" {
		shell = *w.Shell
	}
	if shell != "bash" && shell != "sh" {
		return nil, func() {}, fmt.Errorf("shell %q is not allowed", shell)
	}
	if w.Container == nil || *w.Container == "" {
		return nil, func() {}, errors.New("container is required")
	}
	ref := *w.Container

	all, err := r.docker.Containers(ctx)
	if err != nil {
		return nil, func() {}, fmt.Errorf("list containers: %w", err)
	}
	var target *engine.Container
	for i := range all {
		c := &all[i]
		if c.Labels[LabelTerminal] != "" {
			continue
		}
		if c.Labels[labelID] == ref || c.ID == ref {
			target = c
			break
		}
	}
	if target == nil {
		return nil, func() {}, errors.New("container not found on this node")
	}
	if target.State != engine.StateRunning {
		return nil, func() {}, errors.New("container is not running")
	}
	// Defense-in-depth: refuse exec into any non-platform (foreign) container.
	if !r.isPlatformContainer(ctx, *target) {
		return nil, func() {}, errors.New("container is not managed by the platform")
	}
	pty, err := r.docker.ExecStart(ctx, target.ID, []string{shell}, []string{"TERM=xterm-256color"})
	if err != nil {
		return nil, func() {}, err
	}
	return pty, func() {}, nil
}

func (r *Runner) isPlatformContainer(ctx context.Context, c engine.Container) bool {
	if c.Labels[labelID] != "" || c.Labels[labelMirror] != "" || c.Labels[labelRunnerMirror] != "" || c.Labels[labelRelay] != "" {
		return true
	}
	if c.Labels[engine.LabelTaskID] != "" {
		if c.Labels[labelApplication] != "" {
			return true
		}
		// Check whether the task's Swarm service is a platform service (works on managers).
		if svcID := c.Labels[engine.LabelServiceID]; svcID != "" {
			if svc, err := r.docker.Service(ctx, svcID); err == nil {
				if svc.Labels[labelID] != "" || svc.Labels[labelApplication] != "" {
					return true
				}
				return false
			}
			// On a Swarm worker, Service() returns IsNoSwarm; trust control's resolution for Swarm tasks.
			if info, err := r.docker.Info(ctx); err == nil && info.SwarmRole() == "worker" {
				return true
			}
		}
	}
	return false
}

func (r *Runner) startGlances(ctx context.Context, openLogin func(sealed, sealedFor *string) (*containers.Login, error), w control.WantedTerminal) (*engine.PTYStream, func(), error) {
	if w.Image == nil || *w.Image == "" {
		return nil, func() {}, errors.New("glances image is missing")
	}
	image := *w.Image
	if _, err := r.docker.Image(ctx, image); engine.IsNotFound(err) {
		var login *engine.Login
		if w.Sealed != nil && openLogin != nil {
			unsealed, err := openLogin(w.Sealed, w.SealedFor)
			if err != nil {
				return nil, func() {}, fmt.Errorf("open registry login: %w", err)
			}
			if unsealed != nil {
				login = &engine.Login{Username: unsealed.Username, Password: unsealed.Password}
			}
		}
		if err := r.docker.Pull(ctx, image, login, nil); err != nil {
			return nil, func() {}, fmt.Errorf("pull glances image: %w", err)
		}
	} else if err != nil {
		return nil, func() {}, fmt.Errorf("inspect glances image: %w", err)
	}

	short := w.ID
	if len(short) > 8 {
		short = short[:8]
	}
	name := "nodes-terminal-glances-" + short
	id, _, err := r.docker.Create(ctx, engine.Spec{
		Name:         name,
		Image:        image,
		Labels:       map[string]string{LabelTerminal: w.ID},
		Env:          []string{"TERM=xterm-256color"},
		TTY:          true,
		OpenStdin:    true,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		NetworkMode:  "host",
		PidMode:      "host",
		AutoRemove:   true,
		Binds:        []string{"/var/run/docker.sock:/var/run/docker.sock:ro"},
		Memory:       glancesMemory,
	})
	if err != nil {
		return nil, func() {}, fmt.Errorf("create glances container: %w", err)
	}
	cleanup := func() {
		cctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		_ = r.docker.Remove(cctx, id, engine.Removal{Force: true, AnonymousVolumes: true})
	}
	pty, err := r.docker.AttachStart(ctx, id)
	if err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("start glances container: %w", err)
	}
	return pty, cleanup, nil
}
