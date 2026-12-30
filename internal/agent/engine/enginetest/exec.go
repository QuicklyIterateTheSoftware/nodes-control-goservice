package enginetest

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// ExecHandler runs inside a hijacked fake exec session and returns the exit code.
type ExecHandler func(containerID string, cmd, env []string, rw io.ReadWriter) int

// AttachHandler runs inside a hijacked fake attached container and returns the exit code.
type AttachHandler func(containerID string, cfg Config, rw io.ReadWriter) int

// ResizeRecord records a PTY resize request received by the fake Docker engine.
type ResizeRecord struct {
	Target     string
	Cols, Rows int
}

// ExecRecord records a container exec request received by the fake Docker engine.
type ExecRecord struct {
	ID, ContainerID                              string
	Cmd, Env                                     []string
	AttachStdin, AttachStdout, AttachStderr, Tty bool
	Started, Detach, StartTty                    bool
}

type execInstance struct {
	id, containerID                              string
	cmd, env                                     []string
	attachStdin, attachStdout, attachStderr, tty bool
	started, detach, startTty                    bool
	running                                      bool
	exitCode                                     int
}

type attachInstance struct {
	containerID string
	started     chan struct{}
}

// OnExec sets a custom handler for interactive/attached container exec sessions in tests.
func (e *Engine) OnExec(fn ExecHandler) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onExec = fn
}

// OnExecRun sets a custom handler for non-interactive unattached container execs in tests.
func (e *Engine) OnExecRun(fn ExecHandler) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onExecRun = fn
}

// OnAttach sets a custom handler for attached container sessions in tests.
func (e *Engine) OnAttach(fn AttachHandler) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onAttach = fn
}

// Execs returns a snapshot of all container exec requests received by the fake engine.
func (e *Engine) Execs() []ExecRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]ExecRecord, 0, len(e.execOrder))
	for _, id := range e.execOrder {
		ex := e.execs[id]
		if ex == nil {
			continue
		}
		out = append(out, ExecRecord{
			ID:           ex.id,
			ContainerID:  ex.containerID,
			Cmd:          append([]string(nil), ex.cmd...),
			Env:          append([]string(nil), ex.env...),
			AttachStdin:  ex.attachStdin,
			AttachStdout: ex.attachStdout,
			AttachStderr: ex.attachStderr,
			Tty:          ex.tty,
			Started:      ex.started,
			Detach:       ex.detach,
			StartTty:     ex.startTty,
		})
	}
	return out
}

// Resizes returns a snapshot of all PTY resize calls received by the fake engine.
func (e *Engine) Resizes() []ResizeRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]ResizeRecord, len(e.resizes))
	copy(out, e.resizes)
	return out
}

func (e *Engine) createExec(c call, containerRef string) error {
	var body struct {
		AttachStdin, AttachStdout, AttachStderr, Tty bool
		Env, Cmd                                     []string
	}
	if err := readBody(c.r, &body); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ctr, err := e.find(containerRef)
	if err != nil {
		return err
	}
	if !ctr.state.Running {
		return refuse(409, "Container %s is not running", ctr.id)
	}
	ex := &execInstance{
		id:           newID(),
		containerID:  ctr.id,
		cmd:          body.Cmd,
		env:          body.Env,
		attachStdin:  body.AttachStdin,
		attachStdout: body.AttachStdout,
		attachStderr: body.AttachStderr,
		tty:          body.Tty,
	}
	e.execs[ex.id] = ex
	e.execOrder = append(e.execOrder, ex.id)
	answer(c.w, 201, map[string]string{"Id": ex.id})
	return nil
}

func (e *Engine) startExec(c call, execID string) error {
	var body struct {
		Detach, Tty bool
	}
	if err := readBody(c.r, &body); err != nil {
		return err
	}
	e.mu.Lock()
	ex := e.execs[execID]
	if ex == nil {
		e.mu.Unlock()
		return refuse(404, "No such exec instance: %s", execID)
	}
	ex.started = true
	ex.detach = body.Detach
	ex.startTty = body.Tty
	ex.running = true
	attached := ex.tty || ex.attachStdin || ex.attachStdout || ex.attachStderr
	handler := e.onExec
	if !attached {
		handler = e.onExecRun
	}
	e.mu.Unlock()

	if body.Detach {
		e.mu.Lock()
		ex.running = false
		e.mu.Unlock()
		c.w.WriteHeader(http.StatusOK)
		return nil
	}

	conn, br, err := hijackHTTP(c.w)
	if err != nil {
		return err
	}
	defer conn.Close()

	rw := &bufferedConn{Conn: conn, br: br}
	code := 0
	if handler != nil {
		code = handler(ex.containerID, ex.cmd, ex.env, rw)
	} else if attached {
		code = defaultFakePTY(rw)
	}
	e.mu.Lock()
	ex.running = false
	ex.exitCode = code
	e.mu.Unlock()
	return nil
}

func (e *Engine) resizeExec(c call, execID string) error {
	cols, rows, err := parseResize(c)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.execs[execID] == nil {
		return refuse(404, "No such exec instance: %s", execID)
	}
	e.resizes = append(e.resizes, ResizeRecord{Target: execID, Cols: cols, Rows: rows})
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func (e *Engine) inspectExec(c call, execID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	ex := e.execs[execID]
	if ex == nil {
		return refuse(404, "No such exec instance: %s", execID)
	}
	answer(c.w, 200, map[string]any{"ID": ex.id, "Running": ex.running, "ExitCode": ex.exitCode})
	return nil
}

func (e *Engine) attachContainer(c call, containerRef string) error {
	e.mu.Lock()
	ctr, err := e.find(containerRef)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	att := &attachInstance{containerID: ctr.id, started: make(chan struct{})}
	if ctr.state.Running {
		close(att.started)
	} else {
		e.attaches[ctr.id] = att
	}
	cfg := ctr.config
	handler := e.onAttach
	e.mu.Unlock()

	conn, br, err := hijackHTTP(c.w)
	if err != nil {
		return err
	}
	defer conn.Close()

	// Wait until Start is called (or conn closes).
	<-att.started

	rw := &bufferedConn{Conn: conn, br: br}
	code := 0
	if handler != nil {
		code = handler(ctr.id, cfg, rw)
	} else {
		code = defaultFakePTY(rw)
	}
	e.mu.Lock()
	if live := e.containers[ctr.id]; live != nil {
		live.state.Running = false
		live.state.Status = "exited"
		live.state.ExitCode = code
		live.state.FinishedAt = e.now().UTC()
		if live.config.HostConfig.AutoRemove {
			delete(e.containers, ctr.id)
		}
	}
	delete(e.attaches, ctr.id)
	e.mu.Unlock()
	return nil
}

func (e *Engine) resizeContainer(c call, containerRef string) error {
	cols, rows, err := parseResize(c)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ctr, err := e.find(containerRef)
	if err != nil {
		return err
	}
	e.resizes = append(e.resizes, ResizeRecord{Target: ctr.id, Cols: cols, Rows: rows})
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func parseResize(c call) (int, int, error) {
	cols, err1 := strconv.Atoi(c.query("w"))
	rows, err2 := strconv.Atoi(c.query("h"))
	if err1 != nil || err2 != nil || cols <= 0 || rows <= 0 {
		return 0, 0, refuse(400, "invalid resize dimensions")
	}
	return cols, rows, nil
}

func hijackHTTP(w http.ResponseWriter) (net.Conn, *bufio.Reader, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, refuse(500, "hijack not supported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	if _, err := rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, rw.Reader, nil
}

type bufferedConn struct {
	net.Conn
	br *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.br.Read(p) }

// defaultFakePTY echoes lines until "exit [code]" or EOF.
func defaultFakePTY(rw io.ReadWriter) int {
	buf := make([]byte, 4096)
	var line bytes.Buffer
	for {
		n, err := rw.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			_, _ = rw.Write(chunk)
			line.Write(chunk)
			for {
				s := line.String()
				idx := strings.IndexAny(s, "\r\n")
				if idx < 0 {
					break
				}
				cmd := strings.TrimSpace(s[:idx])
				line.Reset()
				line.WriteString(s[idx+1:])
				if cmd == "exit" {
					return 0
				}
				if rest, ok := strings.CutPrefix(cmd, "exit "); ok {
					if code, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil {
						return code
					}
				}
			}
		}
		if err != nil {
			return 0
		}
	}
}
