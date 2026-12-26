package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

const (
	// maxErrorBody is how much of a refusal is read, maxMessage how much of it is kept.
	maxErrorBody = 64 << 10
	maxMessage   = 2 << 10
)

var (
	errTimeout  = errors.New("no answer in time")
	errSilent   = errors.New("nothing came for too long")
	errTooLarge = errors.New("the answer is too large")
)

// Error is every failure of a call: a refusal by Docker, or no answer.
type Error struct {
	// Op is what was tried, for people: "start container".
	Op string
	// Status is Docker's; 0 when there was no answer that could be used. A pull that Docker let begin and that failed then has 200.
	Status int
	// Message is Docker's own, or what went wrong. It never has a login or a value of the environment.
	Message string

	cause                error
	unreachable, timeout bool
}

func (e *Error) Error() string {
	if e.Status >= 300 {
		return fmt.Sprintf("docker answered %d to %s: %s", e.Status, e.Op, e.Message)
	}
	return fmt.Sprintf("docker: %s: %s", e.Op, e.Message)
}

// Unwrap is the cause, when it was not Docker: a context's error among others.
func (e *Error) Unwrap() error { return e.cause }

func hasStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

// IsNotFound reports a 404. Of a start it may also be the network or the subpath of a volume that is missing: see IsNoContainer.
func IsNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

// IsConflict reports a 409.
func IsConflict(err error) bool { return hasStatus(err, http.StatusConflict) }

// IsNoContainer reports that the container of the call is not there.
func IsNoContainer(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound && strings.Contains(e.Message, "No such container")
}

// IsRemovalInProgress reports that somebody else's removal of the container still runs: it is gone soon.
func IsRemovalInProgress(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusConflict && strings.Contains(e.Message, "is already in progress")
}

// IsUnreachable reports that no Docker is behind the socket: it is missing, refuses, may not be opened, or broke off during the call. In
// the last case the call may have been carried out.
func IsUnreachable(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.unreachable
}

// IsTimeout reports that Docker took the call and did not answer in the client's own time. The call may still be carried out.
func IsTimeout(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.timeout
}

// failure is the error for a call that got no answer, or only a part of one.
func (c *Client) failure(ctx context.Context, op string, err error) error {
	e := &Error{Op: op, cause: err}
	var known *Error
	if errors.As(err, &known) {
		return err
	}
	if ctx.Err() != nil {
		if cause := context.Cause(ctx); cause == errTimeout || cause == errSilent {
			e.timeout, e.cause, e.Message = true, cause, cause.Error()
			return e
		}
		e.cause, e.Message = ctx.Err(), ctx.Err().Error()
		return e
	}
	// url.Error repeats the whole request.
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
		e.cause = err
	}
	var dial *net.OpError
	switch {
	case errors.As(err, &dial) && dial.Op == "dial":
		e.unreachable = true
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed),
		errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		e.unreachable = true
	}
	if e.unreachable {
		// Another Docker may be there next time.
		c.forgetVersion()
	}
	e.Message = err.Error()
	return e
}

// refusal reads the message of an answer with an error status.
func refusal(op string, res *http.Response, secrets hidden) error {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBody))
	return &Error{Op: op, Status: res.StatusCode, Message: message(raw, res.StatusCode, secrets)}
}

func message(raw []byte, status int, secrets hidden) string {
	var body struct {
		Message string `json:"message"`
	}
	text := string(raw)
	if decodeJSON(raw, &body) == nil && body.Message != "" {
		text = body.Message
	}
	if text = strings.TrimSpace(text); text == "" {
		text = http.StatusText(status)
	}
	return clip(secrets.blank(text), maxMessage)
}

// hidden is what must not be in an error: values wherever they are, words only where nothing of a name is beside them.
type hidden struct{ values, words []string }

// blank takes them out of a text of Docker's, also as Go quotes them.
func (h hidden) blank(text string) string {
	for _, s := range h.values {
		if s == "" {
			continue
		}
		quoted := strconv.Quote(s)
		text = strings.ReplaceAll(text, s, "***")
		text = strings.ReplaceAll(text, quoted[1:len(quoted)-1], "***")
	}
	for _, s := range h.words {
		if s != "" {
			text = regexp.MustCompile(`(^|[^\w./:@-])`+regexp.QuoteMeta(s)+`($|[^\w/:@-])`).ReplaceAllString(text, "${1}***${2}")
		}
	}
	return text
}
