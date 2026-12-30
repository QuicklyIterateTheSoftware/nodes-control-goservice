package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// PTYStream is a live hijacked TTY stream into a container exec or attached container.
type PTYStream struct {
	conn     net.Conn
	br       *bufio.Reader
	resize   func(ctx context.Context, cols, rows int) error
	exitCode func(ctx context.Context) (int, error)

	mu     sync.Mutex
	closed bool
}

// Read reads raw TTY bytes from the stream, including any bytes buffered right after the HTTP 101 upgrade.
func (s *PTYStream) Read(p []byte) (int, error) { return s.br.Read(p) }

// Write sends raw input bytes to the container's TTY.
func (s *PTYStream) Write(p []byte) (int, error) { return s.conn.Write(p) }

// SetWriteDeadline sets the write deadline on the underlying hijacked Docker socket.
func (s *PTYStream) SetWriteDeadline(t time.Time) error { return s.conn.SetWriteDeadline(t) }

// Resize changes the PTY dimensions.
func (s *PTYStream) Resize(ctx context.Context, cols, rows int) error {
	if s.resize == nil {
		return nil
	}
	return s.resize(ctx, cols, rows)
}

// ExitCode asks Docker for the process's exit code after the stream ends.
func (s *PTYStream) ExitCode(ctx context.Context) (int, error) {
	if s.exitCode == nil {
		return 0, nil
	}
	return s.exitCode(ctx)
}

// Close closes the underlying unix socket connection.
func (s *PTYStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	return s.conn.Close()
}

func (c *Client) socketPath() string {
	if c.Socket != "" {
		return c.Socket
	}
	return DefaultSocket
}

// hijack dials Docker's unix socket directly and performs an HTTP/1.1 Connection: Upgrade handshake.
func (c *Client) hijack(ctx context.Context, op, path string, query url.Values, body any) (net.Conn, *bufio.Reader, error) {
	v, err := c.negotiated(ctx)
	if err != nil {
		return nil, nil, err
	}
	var payload []byte
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return nil, nil, &Error{Op: op, Message: "the request cannot be written"}
		}
	}
	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "unix", c.socketPath())
	if err != nil {
		return nil, nil, c.failure(ctx, op, err)
	}
	u := url.URL{Scheme: "http", Host: "docker", Path: "/v" + v.String() + path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(payload))
	if err != nil {
		_ = conn.Close()
		return nil, nil, &Error{Op: op, Message: "the request cannot be made"}
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = int64(len(payload))
	}
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, nil, c.failure(ctx, op, err)
	}
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, nil, c.failure(ctx, op, err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols && res.StatusCode/100 != 2 {
		defer res.Body.Close()
		defer conn.Close()
		return nil, nil, refusal(op, res, hidden{})
	}
	return conn, br, nil
}

// ExecStart creates and starts an interactive TTY exec inside a running container.
func (c *Client) ExecStart(ctx context.Context, dockerContainerID string, cmd []string, env []string) (*PTYStream, error) {
	const op = "exec in container"
	if err := checkName(op, dockerContainerID); err != nil {
		return nil, err
	}
	createReq := struct {
		AttachStdin, AttachStdout, AttachStderr, Tty bool
		Env, Cmd                                     []string
	}{true, true, true, true, env, cmd}
	var created struct {
		ID string `json:"Id"`
	}
	if _, err := c.call(ctx, c.within(callTimeout), request{
		op: op, method: http.MethodPost, path: "/containers/" + dockerContainerID + "/exec", body: createReq,
	}, maxInspect, &created); err != nil {
		return nil, err
	}
	if created.ID == "" {
		return nil, &Error{Op: op, Message: "exec create returned no ID"}
	}
	execID := created.ID
	conn, br, err := c.hijack(ctx, op, "/exec/"+execID+"/start", nil, struct {
		Detach, Tty bool
	}{false, true})
	if err != nil {
		return nil, err
	}
	return &PTYStream{
		conn: conn,
		br:   br,
		resize: func(ctx context.Context, cols, rows int) error {
			q := url.Values{"w": {strconv.Itoa(cols)}, "h": {strconv.Itoa(rows)}}
			_, err := c.call(ctx, c.within(callTimeout), request{
				op: "resize exec", method: http.MethodPost, path: "/exec/" + execID + "/resize", query: q,
			}, 0, nil)
			return err
		},
		exitCode: func(ctx context.Context) (int, error) {
			var doc struct {
				Running  bool
				ExitCode int
			}
			if _, err := c.call(ctx, c.within(callTimeout), request{
				op: "inspect exec", method: http.MethodGet, path: "/exec/" + execID + "/json",
			}, maxInspect, &doc); err != nil {
				return 0, err
			}
			return doc.ExitCode, nil
		},
	}, nil
}

// ExecRun creates and runs a bounded, non-interactive exec inside a running container,
// waiting until it finishes or ctx is canceled. All stdio streams are unattached and any
// raw stream bytes are discarded.
func (c *Client) ExecRun(ctx context.Context, dockerContainerID string, cmd []string, env []string) error {
	const op = "run exec in container"
	if err := checkName(op, dockerContainerID); err != nil {
		return err
	}
	createReq := struct {
		AttachStdin, AttachStdout, AttachStderr, Tty bool
		Env, Cmd                                     []string
	}{false, false, false, false, env, cmd}
	var created struct {
		ID string `json:"Id"`
	}
	if _, err := c.call(ctx, c.within(callTimeout), request{
		op: op, method: http.MethodPost, path: "/containers/" + dockerContainerID + "/exec", body: createReq,
	}, maxInspect, &created); err != nil {
		return err
	}
	if created.ID == "" {
		return &Error{Op: op, Message: "exec create returned no ID"}
	}
	conn, br, err := c.hijack(ctx, op, "/exec/"+created.ID+"/start", nil, struct {
		Detach, Tty bool
	}{false, false})
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := io.Copy(io.Discard, br); err != nil {
		return c.failure(ctx, op, err)
	}
	return nil
}

// AttachStart attaches a hijacked TTY stream to a newly created container and starts it.
func (c *Client) AttachStart(ctx context.Context, dockerContainerID string) (*PTYStream, error) {
	const op = "attach container"
	if err := checkName(op, dockerContainerID); err != nil {
		return nil, err
	}
	q := url.Values{"stream": {"1"}, "stdin": {"1"}, "stdout": {"1"}, "stderr": {"1"}}
	conn, br, err := c.hijack(ctx, op, "/containers/"+dockerContainerID+"/attach", q, nil)
	if err != nil {
		return nil, err
	}
	if _, err := c.Start(ctx, dockerContainerID); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("start attached container: %w", err)
	}
	return &PTYStream{
		conn: conn,
		br:   br,
		resize: func(ctx context.Context, cols, rows int) error {
			q := url.Values{"w": {strconv.Itoa(cols)}, "h": {strconv.Itoa(rows)}}
			_, err := c.call(ctx, c.within(callTimeout), request{
				op: "resize container", method: http.MethodPost, path: "/containers/" + dockerContainerID + "/resize", query: q,
			}, 0, nil)
			return err
		},
		exitCode: func(ctx context.Context) (int, error) {
			d, err := c.Inspect(ctx, dockerContainerID)
			if IsNotFound(err) {
				// AutoRemove may already have removed the container once it exited.
				return 0, nil
			}
			if err != nil {
				return 0, err
			}
			return d.State.ExitCode, nil
		},
	}, nil
}
