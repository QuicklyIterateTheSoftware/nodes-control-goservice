// Package engine is a client of the Docker Engine API over its unix socket, with just the calls and fields that running containers
// for somebody else needs. It knows nothing of who that is.
//
// What it relies on was read in the API's documents of v1.44 and v1.52 and in moby's source at v29.1.0 and v25.0.0, with the swarmkit in them; a comment says so where the
// daemon does something else than one expects. Engines: API 1.44 (Docker 25) and later.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// DefaultSocket is where Docker listens. Under systemd the socket may belong to docker.socket: then a call starts a stopped Docker, and waits.
const DefaultSocket = "/var/run/docker.sock"

const (
	dialTimeout = 5 * time.Second
	// callTimeout is that of a call which only reads or notes something.
	callTimeout = 30 * time.Second
	// workTimeout is that of a create, start or remove: these mount, copy an image's files into a new volume, or delete a file system.
	workTimeout = 3 * time.Minute
	// initTimeout is that of a new swarm: Docker makes keys and elects a leader before it answers, and names no limit.
	initTimeout = time.Minute
	// sizesTimeout is that of the volumes' sizes: Docker walks through every file.
	sizesTimeout = 10 * time.Minute
	// imagesTimeout is that of the images with their shared sizes: Docker asks its store for every layer of every image.
	imagesTimeout = 5 * time.Minute
	// stopExtra comes on top of a stop's own timeout: after it Docker kills, and waits up to 12 s for that.
	stopExtra = 15 * time.Second
	// pullSilence ends a pull in which nothing comes any more.
	pullSilence = 5 * time.Minute
)

const (
	maxInspect = 4 << 20
	maxList    = 8 << 20
	// maxSwarmList is for services and tasks: each service has its whole specification twice, and each task has it again.
	maxSwarmList = 64 << 20
	// maxStreamed bounds one message of a stream.
	maxStreamed = 1 << 20
)

// apiVersion is one of the Engine API.
type apiVersion struct{ major, minor int }

var (
	oldest = apiVersion{1, 44}
	// written is the newest that this client was written for. 1.53 and later answer some calls differently.
	written = apiVersion{1, 52}
	// subpaths is the first with VolumeOptions.Subpath.
	subpaths = apiVersion{1, 45}
)

func (v apiVersion) String() string { return fmt.Sprintf("%d.%d", v.major, v.minor) }

func (v apiVersion) less(w apiVersion) bool {
	return v.major < w.major || v.major == w.major && v.minor < w.minor
}

func parseVersion(s string) (v apiVersion, ok bool) {
	major, minor, ok := strings.Cut(s, ".")
	var e1, e2 error
	v.major, e1 = strconv.Atoi(major)
	v.minor, e2 = strconv.Atoi(minor)
	return v, ok && e1 == nil && e2 == nil
}

// Client calls one Docker. Its zero value calls the one of this machine. It is safe for concurrent use; the fields are set before the first call.
type Client struct {
	// Socket is the path of the socket; "" is DefaultSocket.
	Socket string
	// Timeout takes the place of the calls' own timeouts, and of the 15 s that a stop has beyond its own; 0 leaves them. For tests.
	Timeout time.Duration
	// PullSilence is how long a pull may bring nothing; 0 is 5 minutes.
	PullSilence time.Duration

	once sync.Once
	http *http.Client

	mu      sync.Mutex
	version apiVersion // zero: to be negotiated
}

// New is a client for the Docker at a socket.
func New(socket string) *Client { return &Client{Socket: socket} }

func (c *Client) client() *http.Client {
	c.once.Do(func() {
		socket := c.Socket
		if socket == "" {
			socket = DefaultSocket
		}
		c.http = &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "unix", socket)
				},
				// A connection for each call: one that was kept would fail a call after each restart of Docker.
				DisableKeepAlives:  true,
				DisableCompression: true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	})
	return c.http
}

func (c *Client) within(own time.Duration) time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return own
}

func (c *Client) forgetVersion() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.version = apiVersion{}
}

// request is one call.
type request struct {
	op, method, path string
	query            url.Values
	body             any
	// tar is sent as it is, in the place of body.
	tar []byte
	// login is the header for the registry.
	login string
	// secrets must not be in an error.
	secrets hidden
}

// send makes a call and gives the open answer, which is a 2xx or a 304.
func (c *Client) send(ctx context.Context, r request) (*http.Response, error) {
	for try := 0; ; try++ {
		v, err := c.negotiated(ctx)
		if err != nil {
			return nil, err
		}
		res, err := c.exchange(ctx, "/v"+v.String()+r.path, r)
		var refused *Error
		if try == 0 && errors.As(err, &refused) && refused.Status == http.StatusBadRequest && strings.HasPrefix(refused.Message, "client version ") {
			// "client version 1.52 is too new": another Docker is there since the last call. It did nothing.
			c.forgetVersion()
			continue
		}
		return res, err
	}
}

// exchange makes a call once, on a path that has the version already.
func (c *Client) exchange(ctx context.Context, path string, r request) (*http.Response, error) {
	var body io.Reader
	if r.body != nil {
		raw, err := json.Marshal(r.body)
		if err != nil {
			return nil, &Error{Op: r.op, Message: "the request cannot be written"}
		}
		body = bytes.NewReader(raw)
	}
	kind := "application/json"
	if r.tar != nil {
		body, kind = bytes.NewReader(r.tar), "application/x-tar"
	}
	u := url.URL{Scheme: "http", Host: "docker", Path: path, RawQuery: r.query.Encode()}
	req, err := http.NewRequestWithContext(ctx, r.method, u.String(), body)
	if err != nil {
		return nil, &Error{Op: r.op, Message: "the request cannot be made"}
	}
	if body != nil {
		req.Header.Set("Content-Type", kind)
	}
	if r.login != "" {
		req.Header.Set("X-Registry-Auth", r.login)
	}
	res, err := c.client().Do(req)
	if err != nil {
		return nil, c.failure(ctx, r.op, err)
	}
	if res.StatusCode/100 != 2 && res.StatusCode != http.StatusNotModified {
		defer res.Body.Close()
		return nil, refusal(r.op, res, r.secrets)
	}
	return res, nil
}

// call makes a call with a timeout, and reads the answer into out unless that is nil. changed is false for a 304.
func (c *Client) call(ctx context.Context, timeout time.Duration, r request, limit int64, out any) (changed bool, err error) {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, errTimeout)
	defer cancel()
	res, err := c.send(ctx, r)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if out == nil {
		return res.StatusCode != http.StatusNotModified, nil
	}
	return true, c.read(ctx, r.op, res.Body, limit, out)
}

// read reads a whole answer. Into a *json.RawMessage it goes as it came.
func (c *Client) read(ctx context.Context, op string, body io.Reader, limit int64, out any) error {
	b := &bounded{r: body, left: limit}
	var err error
	if raw, ok := out.(*json.RawMessage); ok {
		*raw, err = io.ReadAll(b)
	} else {
		err = json.NewDecoder(b).Decode(out)
	}
	if err == nil {
		return nil
	}
	return c.unread(ctx, op, err)
}

// unread is the error for an answer that broke off or is not what it should be.
func (c *Client) unread(ctx context.Context, op string, err error) error {
	var syntax *json.SyntaxError
	var kind *json.UnmarshalTypeError
	switch {
	case errors.Is(err, errTooLarge):
		return &Error{Op: op, Message: errTooLarge.Error(), cause: errTooLarge}
	case errors.As(err, &syntax), errors.As(err, &kind):
		// Not the error's own text, which may quote the document.
		return &Error{Op: op, Message: "the answer cannot be understood"}
	}
	return c.failure(ctx, op, err)
}

func decodeJSON(raw []byte, out any) error { return json.Unmarshal(raw, out) }

// bounded fails once more than left bytes came.
type bounded struct {
	r    io.Reader
	left int64
}

func (b *bounded) Read(p []byte) (int, error) {
	if b.left <= 0 {
		// The end may be exactly here.
		var one [1]byte
		if n, err := b.r.Read(one[:]); n == 0 {
			return 0, err
		}
		return 0, errTooLarge
	}
	n, err := b.r.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	return n, err
}

// messages reads a stream of JSON documents, each at most maxStreamed long.
type messages struct {
	b   *bounded
	dec *json.Decoder
}

func newMessages(r io.Reader) *messages {
	b := &bounded{r: r}
	return &messages{b: b, dec: json.NewDecoder(b)}
}

func (m *messages) next(out any) error {
	m.b.left = maxStreamed
	return m.dec.Decode(out)
}

var (
	names   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	partial = regexp.MustCompile(`^[0-9a-f]{1,63}$`)
)

// checkName refuses what would be another path, and what Docker might take for the beginning of an ID: it would then act on something else.
func checkName(op, name string) error {
	if len(name) > 255 || !names.MatchString(name) {
		return &Error{Op: op, Message: fmt.Sprintf("%q is not a name or an ID", clip(name, 100))}
	}
	if partial.MatchString(name) {
		return &Error{Op: op, Message: fmt.Sprintf("%q could be the beginning of another one's ID", name)}
	}
	return nil
}

// checkWhole refuses only what would be another path: for names that are never taken for the beginning of an ID.
func checkWhole(op, name string) error {
	if partial.MatchString(name) {
		return nil
	}
	return checkName(op, name)
}

// filters writes them as the daemon's own client does.
func filters(of map[string][]string) string {
	out := map[string]map[string]bool{}
	for key, values := range of {
		for _, v := range values {
			if out[key] == nil {
				out[key] = map[string]bool{}
			}
			out[key][v] = true
		}
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}

// clip cuts a text to at most n bytes, not within a character.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// moment is a time of Docker's. "0001-01-01T00:00:00Z" is never, and so is "".
type moment struct{ time.Time }

func (m *moment) UnmarshalJSON(raw []byte) error {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.IsZero() {
		t = time.Time{}
	}
	m.Time = t
	return nil
}

// unixNano writes a time as the queries want it.
func unixNano(t time.Time) string { return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond()) }
