package engine_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

func TestExecAndAttachPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := enginetest.New(t)
	d.Load("example:1", enginetest.Image{})
	c := engine.New(d.Socket)

	id, _, err := c.Create(ctx, engine.Spec{Name: "app", Image: "example:1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(ctx, id); err != nil {
		t.Fatal(err)
	}

	pty, err := c.ExecStart(ctx, id, []string{"sh"}, []string{"TERM=xterm-256color"})
	if err != nil {
		t.Fatal(err)
	}
	if err := pty.Resize(ctx, 120, 40); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(pty, "hello\nexit 7\n"); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(pty)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "hello") {
		t.Fatalf("exec output = %q, want hello", string(got))
	}
	code, err := pty.ExitCode(ctx)
	if err != nil || code != 7 {
		t.Fatalf("exec exitCode = %d, %v, want 7", code, err)
	}
	_ = pty.Close()

	// AttachStart on an ephemeral TTY container (like glances).
	gid, _, err := c.Create(ctx, engine.Spec{
		Name:         "glances-test",
		Image:        "example:1",
		TTY:          true,
		OpenStdin:    true,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		PidMode:      "host",
		NetworkMode:  "host",
		AutoRemove:   true,
		Binds:        []string{"/var/run/docker.sock:/var/run/docker.sock:ro"},
		Memory:       256 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	apty, err := c.AttachStart(ctx, gid)
	if err != nil {
		t.Fatal(err)
	}
	if err := apty.Resize(ctx, 100, 30); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(apty, "load\nexit 0\n"); err != nil {
		t.Fatal(err)
	}
	agot, err := io.ReadAll(apty)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agot), "load") {
		t.Fatalf("attach output = %q, want load", string(agot))
	}
	acode, err := apty.ExitCode(ctx)
	if err != nil || acode != 0 {
		t.Fatalf("attach exitCode = %d, %v, want 0", acode, err)
	}
	_ = apty.Close()

	resizes := d.Resizes()
	if len(resizes) != 2 || resizes[0].Cols != 120 || resizes[0].Rows != 40 || resizes[1].Cols != 100 || resizes[1].Rows != 30 {
		t.Fatalf("resizes = %+v", resizes)
	}
}

func TestExecRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := enginetest.New(t)
	d.Load("example:1", enginetest.Image{})
	c := engine.New(d.Socket)

	id, _, err := c.Create(ctx, engine.Spec{Name: "app", Image: "example:1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(ctx, id); err != nil {
		t.Fatal(err)
	}

	// 1. Runs non-attached exec, waits for completion, and discards output.
	ran := make(chan struct{})
	d.OnExecRun(func(containerID string, cmd, env []string, rw io.ReadWriter) int {
		_, _ = io.WriteString(rw, "discarded-output\n")
		close(ran)
		return 0
	})
	wantCmd := []string{"sh", "-c", "true", "_", "tag-1"}
	if err := c.ExecRun(ctx, id, wantCmd, nil); err != nil {
		t.Fatalf("ExecRun failed: %v", err)
	}
	<-ran

	execs := d.Execs()
	if len(execs) != 1 {
		t.Fatalf("expected 1 exec, got %d", len(execs))
	}
	got := execs[0]
	if got.ContainerID != id || !slices.Equal(got.Cmd, wantCmd) || len(got.Env) != 0 {
		t.Fatalf("unexpected exec record: %+v", got)
	}
	if got.AttachStdin || got.AttachStdout || got.AttachStderr || got.Tty || !got.Started || got.Detach || got.StartTty {
		t.Fatalf("expected non-attached non-TTY non-detached exec, got %+v", got)
	}

	// 2. Respects ctx cancellation while waiting for exec to complete.
	started := make(chan struct{})
	unblock := make(chan struct{})
	d.OnExecRun(func(_ string, _, _ []string, rw io.ReadWriter) int {
		close(started)
		buf := make([]byte, 16)
		_, _ = rw.Read(buf)
		close(unblock)
		return 0
	})
	runCtx, runCancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.ExecRun(runCtx, id, []string{"sh", "-c", "sleep 60"}, nil)
	}()
	<-started
	runCancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ExecRun did not return promptly after ctx cancel")
	}
	<-unblock

	// 3. Stopped container returns 409 conflict; missing container returns 404.
	if _, err := c.Stop(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.ExecRun(ctx, id, []string{"sh", "-c", "true"}, nil); !engine.IsConflict(err) {
		t.Fatalf("expected conflict on stopped container, got %v", err)
	}
	if err := c.ExecRun(ctx, "no-such-container", []string{"sh", "-c", "true"}, nil); !engine.IsNotFound(err) {
		t.Fatalf("expected not found on missing container, got %v", err)
	}
}

func TestSwarmConfigs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := enginetest.New(t)
	d.SetSwarm("manager")
	id := d.AddConfig("app-config", map[string]string{"qits.nodes.id": "abc"}, []byte("secret-config-data"))
	d.AddConfig("foreign-config", map[string]string{"other": "1"}, []byte("other-data"))
	c := engine.New(d.Socket)

	all, err := c.Configs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("got %d configs, want 2", len(all))
	}
	mine, err := c.Configs(ctx, "qits.nodes.id")
	if err != nil {
		t.Fatal(err)
	}
	if len(mine) != 1 || mine[0].ID != id || mine[0].Name != "app-config" {
		t.Fatalf("got %+v", mine)
	}
}
