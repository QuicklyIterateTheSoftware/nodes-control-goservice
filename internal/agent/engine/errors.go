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
	"slices"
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

// Words are an error's for people, without how this program talks to Docker.
func Words(err error) string {
	var e *Error
	if errors.As(err, &e) {
		text := e.Message
		if _, after, ok := strings.Cut(text, " desc = "); ok && strings.HasPrefix(text, "rpc error:") {
			text = after
		}
		return text
	}
	return err.Error()
}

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

// IsNoSwarm reports that the swarm did not answer: this node is no manager (503), or the managers have no leader or no quorum. Nothing is known then of what is in it.
func IsNoSwarm(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Status == http.StatusServiceUnavailable || e.Status == http.StatusInternalServerError &&
		(strings.Contains(e.Message, "does not have a leader") || strings.Contains(e.Message, "code = DeadlineExceeded") || strings.Contains(e.Message, "context deadline exceeded"))
}

// IsOutOfSequence reports that somebody, or Swarm itself, has changed the service since the version that an update names. Docker answers 500 to that.
func IsOutOfSequence(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status >= 400 && strings.Contains(e.Message, "update out of sequence")
}

// IsInUse reports that a service uses the secret that should be removed. Docker answers 400 to that, not 409.
func IsInUse(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusBadRequest && strings.Contains(e.Message, " is in use by the following service")
}

var missing = regexp.MustCompile(`(?:^|desc = )(?:network \S+ not found|secrets? not found: )`)

// IsMissingReference reports that a service was refused because a network or a secret of its is not there. Docker answers 500 and 400 to these, not 404.
func IsMissingReference(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Status == http.StatusBadRequest || e.Status == http.StatusInternalServerError) && missing.MatchString(e.Message)
}

// PullFailure is a kind of failed pull. The values are the reasons of the contract.
type PullFailure string

// The kinds of a failed pull.
const (
	PullImageMissing    PullFailure = "image-missing"
	PullRegistryRefused PullFailure = "registry-refused"
	PullFailed          PullFailure = "pull-failed"
)

// ClassifyPull tells them apart by the words, as Docker gives no status of the registry's. A registry that wants a login says that before it says whether the
// image is there, so the words for a refusal count first; and an error of the machine's own store may say "not found" of a layer.
func ClassifyPull(err error) PullFailure {
	var e *Error
	if !errors.As(err, &e) || e.Status == 0 {
		return PullFailed
	}
	text := strings.ToLower(e.Message)
	has := func(words ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(text, w) })
	}
	switch {
	case has("pull access denied", "docker login", "authorization failed", "no basic auth credentials", "unauthorized", "authentication required"):
		return PullRegistryRefused
	case has("failed to register layer", "failed to extract layer", "failed to cleanup", "snapshot"):
		return PullFailed
	case has("manifest unknown", "not found", "name unknown", "repository does not exist"):
		return PullImageMissing
	}
	return PullFailed
}

// badNetwork knows, by the words of Docker and of Go, the failures after which another try can help. Docker has no status for them.
var badNetwork = regexp.MustCompile(`(?i)dial tcp|dial udp|i/o timeout|timed? ?out|deadline exceeded|connection (refused|reset|closed)|broken pipe|unexpected EOF|: EOF$|no such host|` +
	`name resolution|server misbehaving|network is unreachable|no route to host|too ?many ?requests|request canceled|(bad gateway|service unavailable|gateway time-?out)|` +
	`(status|status code|code):? ?(429|500|502|503|504)\b`)

// IsBadNetwork reports that a pull broke off on the way to the registry, or that the registry was too busy: another try can help.
func IsBadNetwork(err error) bool {
	return err != nil && (IsTimeout(err) || badNetwork.MatchString(err.Error()))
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
