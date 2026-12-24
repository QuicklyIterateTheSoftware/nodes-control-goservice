// Package control is the only place where the agent talks to the control service: joining, the peer list, the
// report, and every refusal that the agent reacts to. docs/contract.md has the calls; the pact in
// internal/agent/contracts holds this package to the service's own recordings.
package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// The codes of refusals that the agent reacts to.
const (
	AgentRefused   = "agent-refused"
	ClockSkew      = "clock-skew"
	TokenReplayed  = "token-replayed"
	TokenRefused   = "token-refused"
	KeyInUse       = "key-in-use"
	NetworkFull    = "network-full"
	Unavailable    = "unavailable"
	RateLimited    = "rate-limited"
	InvalidRequest = "invalid-request"
)

const (
	tokenLife = time.Minute
	// callTimeout is that of a call which does not wait.
	callTimeout = 15 * time.Second
	// MaxWait is how long the service lets a call wait for a change.
	MaxWait = 50 * time.Second
)

// Refusal is an answer of the control service other than the one that was asked for.
type Refusal struct {
	Status int
	Code   string // empty when the answer is not the service's
	// Message is for people.
	Message string
	// RetryAfter is set with a 429 that says it.
	RetryAfter time.Duration

	serverTime time.Time
}

func (r *Refusal) Error() string {
	if r.Code == "" {
		return fmt.Sprintf("the control service answered %d", r.Status)
	}
	return fmt.Sprintf("the control service answered %d %s: %s", r.Status, r.Code, r.Message)
}

// Is reports whether err is the refusal with this status and code.
func Is(err error, status int, code string) bool {
	var r *Refusal
	return errors.As(err, &r) && r.Status == status && r.Code == code
}

// Client calls the control service.
type Client struct {
	// Base is the service's URL, without a slash at its end: the address to begin with (way.go).
	Base string
	// PrivateAgain is for tests; 0 is the real thing.
	PrivateAgain time.Duration
	// Learned is called with a key of the service that is another one than before.
	Learned func(ed25519.PublicKey)
	// Audience is whom the agent's tokens are for: nodes-control.<domain>.
	Audience string
	// HTTP must not follow redirects.
	HTTP *http.Client
	// Now is this machine's clock.
	Now func() time.Time

	// ID and Key are the node's id and signing key; not needed to join.
	ID  string
	Key ed25519.PrivateKey

	mu sync.Mutex
	// skew is what to add to this machine's clock to have the service's.
	skew time.Duration
	// way is the address that worked last, and tried when the private one was tried last.
	way   string
	tried time.Time
	// serviceKey is what the answers at the public address are signed with (answer.go).
	serviceKey ed25519.PublicKey
}

// Join sends a join token with the public halves of the two keys. The answer is the node's peer list, as it came.
// The same call again is harmless: a lost answer is asked for again with the same keys. It goes to Base only: whoever
// chose the private address does not want the ingress to see the token.
func (c *Client) Join(ctx context.Context, token, publicKey, signingKey string) ([]byte, error) {
	body, err := json.Marshal(map[string]string{"token": token, "publicKey": publicKey, "signingKey": signingKey})
	if err != nil {
		return nil, err
	}
	if Public(c.Base) && c.ServiceKey() == nil {
		return nil, ErrNoKey
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/join", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	_, raw, err := c.send(r, call{sum64(body), http.MethodPost, "/join", body}, http.StatusOK)
	return raw, err
}

// Peers reads the peer list, as it came, and its ETag. With the ETag of the last one it waits up to wait for a
// change; the list is nil when there was none. At the public address nobody waits: it answers at once.
func (c *Client) Peers(ctx context.Context, etag string, wait time.Duration) (raw []byte, newETag string, err error) {
	header := http.Header{}
	if etag != "" {
		header.Set("If-None-Match", etag)
	} else {
		wait = 0
	}
	res, raw, err := c.signed(ctx, http.MethodGet, "/nodes/api/agent/peers", nil, header, wait, http.StatusOK, http.StatusNotModified)
	if err != nil {
		return nil, "", err
	}
	if res.StatusCode == http.StatusNotModified {
		if tag := res.Header.Get("ETag"); tag != "" && tag != etag {
			// The ingress has asked for a newer list than the one here, and would keep that back.
			return nil, "", fmt.Errorf("the control service was asked for %s, not for %s", tag, etag)
		}
		return nil, etag, nil
	}
	return raw, res.Header.Get("ETag"), nil
}

// Report sends what the agent says of its machine and its paths.
func (c *Client) Report(ctx context.Context, report Report) error {
	body := func(now time.Time) ([]byte, error) { return json.Marshal(report.fitted(now)) }
	_, _, err := c.signed(ctx, http.MethodPut, "/nodes/api/agent/report", body, http.Header{"Content-Type": {"application/json"}}, 0, http.StatusNoContent)
	return err
}

// signed makes a call with a new token. It repeats it once when only the token was wrong and a new one can help.
func (c *Client) signed(ctx context.Context, method, path string, body func(now time.Time) ([]byte, error), header http.Header, wait time.Duration, good ...int) (*http.Response, []byte, error) {
	for try := 0; ; try++ {
		var res *http.Response
		var raw []byte
		err := c.reach(ctx, func(base string) (err error) {
			res, raw, err = c.once(ctx, method, base, path, body, header, wait, good...)
			return err
		})
		var refusal *Refusal
		if try > 0 || !errors.As(err, &refusal) || refusal.Status != http.StatusUnauthorized {
			return res, raw, err
		}
		switch refusal.Code {
		case ClockSkew:
			if refusal.serverTime.IsZero() {
				return res, raw, err
			}
			c.mu.Lock()
			c.skew = refusal.serverTime.Sub(c.Now())
			c.mu.Unlock()
		case TokenReplayed:
		default:
			return res, raw, err
		}
	}
}

// Skew is how much the service's clock is ahead of this machine's, as far as a refusal told it.
func (c *Client) Skew() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.skew
}

func (c *Client) once(ctx context.Context, method, base, path string, body func(now time.Time) ([]byte, error), header http.Header, wait time.Duration, good ...int) (*http.Response, []byte, error) {
	now := c.Now().Add(c.Skew())
	var content []byte
	if body != nil {
		var err error
		if content, err = body(now); err != nil {
			return nil, nil, err
		}
	}
	id := make([]byte, 24)
	if _, err := rand.Read(id); err != nil {
		return nil, nil, err
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"sub": strings.ToLower(c.ID), "aud": c.Audience, "iat": now.Unix(), "exp": now.Add(tokenLife).Unix(), "jti": base64.RawURLEncoding.EncodeToString(id),
		"htm": method, "htu": path, "body": sum64(content), // for this call, and no other
	}).SignedString(c.Key)
	if err != nil {
		return nil, nil, err
	}
	if Public(base) {
		wait = 0
	}
	ctx, cancel := context.WithTimeout(ctx, wait+callTimeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(content))
	if err != nil {
		return nil, nil, err
	}
	r.Header = header.Clone()
	if wait > 0 {
		r.Header.Set("Prefer", "wait="+strconv.Itoa(int(wait.Seconds())))
	}
	r.Header.Set("Nodes-Agent-Token", token)
	return c.send(r, call{sum64([]byte(token)), method, path, content}, good...)
}

// send reads the whole answer to sent, which r carries, and turns one with another status into a Refusal.
func (c *Client) send(r *http.Request, sent call, good ...int) (*http.Response, []byte, error) {
	r.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(r)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxList+1))
	if err != nil {
		return nil, nil, err
	}
	if !Public(r.URL.Scheme + "://" + r.URL.Host) {
		c.learn(res.Header)
	} else if err := c.verify(c.ServiceKey(), res, raw, sent); err != nil {
		return nil, nil, fmt.Errorf("the public address answered %d, but %w", res.StatusCode, err)
	}
	for _, status := range good {
		if res.StatusCode == status {
			return res, raw, nil
		}
	}
	refusal := &Refusal{Status: res.StatusCode}
	var problem struct {
		Code       string    `json:"code"`
		Message    string    `json:"message"`
		ServerTime time.Time `json:"serverTime"`
	}
	if json.Unmarshal(raw, &problem) == nil {
		refusal.Code, refusal.Message, refusal.serverTime = problem.Code, problem.Message, problem.ServerTime
	}
	if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && s >= 0 {
		refusal.RetryAfter = min(time.Duration(s)*time.Second, 10*time.Minute)
	}
	return nil, nil, refusal
}
