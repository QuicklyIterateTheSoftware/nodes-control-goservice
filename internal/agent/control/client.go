// Package control is the only place where the agent talks to the control service: joining, the peer list, the
// report, the measured resources, the containers, and every refusal that the agent reacts to. docs/contract.md has the calls; the pact in
// internal/agent/contracts holds this package to the service's own recordings.
package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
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
	// Base is the service's URL, without a slash at its end.
	Base string
	// Audience is whom the agent's tokens are for: nodes-control.<domain>.
	Audience string
	// HTTP must not follow redirects.
	HTTP *http.Client
	// Now is this machine's clock.
	Now func() time.Time

	// DownloadKey is that of the join token, for the public ingress, which takes it off; "" sends none.
	DownloadKey string

	// ID and Key are the node's id and signing key; not needed to join.
	ID  string
	Key ed25519.PrivateKey

	mu sync.Mutex
	// skew is what to add to this machine's clock to have the service's.
	skew time.Duration
}

// With is the same node over other connections.
func (c *Client) With(h *http.Client) *Client {
	return &Client{Base: c.Base, Audience: c.Audience, HTTP: h, Now: c.Now, ID: c.ID, Key: c.Key, skew: c.Skew()}
}

// Join sends a join token with the public halves of the two keys. The answer is the node's peer list, as it came.
// The same call again is harmless: a lost answer is asked for again with the same keys. The answer has to be signed with
// serviceKey: the public ingress, which ends the TLS of a join from outside, could give another list.
func (c *Client) Join(ctx context.Context, token string, serviceKey ed25519.PublicKey, publicKey, signingKey string) ([]byte, error) {
	body, err := json.Marshal(map[string]string{"token": token, "publicKey": publicKey, "signingKey": signingKey})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/join", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	if c.DownloadKey != "" {
		r.Header.Set("Qits-Key", c.DownloadKey)
	}
	res, raw, err := c.send(r, maxList, http.StatusOK)
	if err != nil {
		return nil, err
	}
	asked, answered := sha256.Sum256(body), sha256.Sum256(raw)
	signature, err := base64.RawURLEncoding.Strict().DecodeString(res.Header.Get("Answer-Signature"))
	if err != nil || !ed25519.Verify(serviceKey, slices.Concat([]byte("nodes join\n"), asked[:], answered[:]), signature) {
		return nil, errors.New("the answer to the join is not signed by the control service that made the token")
	}
	return raw, nil
}

// Peers reads the peer list, as it came, and its ETag. With the ETag of the last one it waits up to wait for a
// change; the list is nil when there was none.
func (c *Client) Peers(ctx context.Context, etag string, wait time.Duration) (raw []byte, newETag string, err error) {
	header := http.Header{}
	if etag != "" {
		header.Set("If-None-Match", etag)
		header.Set("Prefer", "wait="+strconv.Itoa(int(wait.Seconds())))
	} else {
		wait = 0
	}
	res, raw, err := c.signed(ctx, http.MethodGet, "/nodes/api/agent/peers", nil, header, wait, http.StatusOK, http.StatusNotModified)
	if err != nil {
		return nil, "", err
	}
	if res.StatusCode == http.StatusNotModified {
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
		res, raw, err := c.once(ctx, method, path, body, header, wait, good...)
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

// most is how much of an answer to a call is read: a larger one is refused by whoever reads it.
func most(path string) int64 {
	if path == containersPath {
		return maxWanted
	}
	return maxList
}

func (c *Client) once(ctx context.Context, method, path string, body func(now time.Time) ([]byte, error), header http.Header, wait time.Duration, good ...int) (*http.Response, []byte, error) {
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
		"sub": strings.ToLower(c.ID), "aud": c.Audience, "iat": now.Unix(), "exp": now.Add(tokenLife).Unix(),
		"jti": base64.RawURLEncoding.EncodeToString(id),
	}).SignedString(c.Key)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, wait+callTimeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, c.Base+path, bytes.NewReader(content))
	if err != nil {
		return nil, nil, err
	}
	r.Header = header.Clone()
	r.Header.Set("Nodes-Agent-Token", token)
	return c.send(r, most(path), good...)
}

// send reads the whole answer, and turns one with another status into a Refusal.
func (c *Client) send(r *http.Request, most int64, good ...int) (*http.Response, []byte, error) {
	r.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(r)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, most+1))
	if err != nil {
		return nil, nil, err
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
