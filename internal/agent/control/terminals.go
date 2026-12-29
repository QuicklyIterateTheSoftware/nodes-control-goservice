package control

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Terminal kinds in WantedTerminal.
const (
	TerminalKindExec    = "EXEC"
	TerminalKindGlances = "GLANCES"
)

// WantedTerminal is a terminal session that a person opened on this node and that waits for the agent stream.
type WantedTerminal struct {
	ID        string  `json:"id"`
	Kind      string  `json:"kind"`
	Container *string `json:"container"`
	Shell     *string `json:"shell"`
	Image     *string `json:"image"`
	Sealed    *string `json:"sealed"`
	SealedFor *string `json:"sealedFor"`
}

// parseTerminals reads the optional terminals array of a wanted list, dropping malformed entries.
func parseTerminals(raw json.RawMessage) []WantedTerminal {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var list []WantedTerminal
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	var out []WantedTerminal
	seen := map[string]bool{}
	for _, t := range list {
		if !uuidForm.MatchString(t.ID) || seen[t.ID] {
			continue
		}
		if t.Kind != TerminalKindExec && t.Kind != TerminalKindGlances {
			continue
		}
		if t.Kind == TerminalKindExec {
			if t.Container == nil || !printable(*t.Container, 1, 255) {
				continue
			}
			if t.Shell != nil && *t.Shell != "bash" && *t.Shell != "sh" {
				continue
			}
		} else {
			if t.Image == nil || !image(*t.Image) {
				continue
			}
			if checkSealed(nil, t.Sealed, t.SealedFor) != nil {
				continue
			}
		}
		seen[t.ID] = true
		out = append(out, t)
	}
	return out
}

// OpenTerminal opens the bidirectional binary frame stream for a terminal over the client's existing HTTP/2 transport.
// The caller owns the returned *http.Response and must close res.Body when done.
func (c *Client) OpenTerminal(ctx context.Context, id string, body func() io.Reader) (*http.Response, error) {
	path := "/nodes/api/agent/terminals/" + url.PathEscape(id)
	for try := 0; ; try++ {
		res, err := c.openTerminalOnce(ctx, path, body())
		var refusal *Refusal
		if try > 0 || !errors.As(err, &refusal) || refusal.Status != http.StatusUnauthorized {
			return res, err
		}
		switch refusal.Code {
		case ClockSkew:
			if refusal.serverTime.IsZero() {
				return nil, err
			}
			c.mu.Lock()
			c.skew = refusal.serverTime.Sub(c.Now())
			c.mu.Unlock()
		case TokenReplayed:
		default:
			return nil, err
		}
	}
}

func (c *Client) openTerminalOnce(ctx context.Context, path string, body io.Reader) (*http.Response, error) {
	now := c.Now().Add(c.Skew())
	nonce := make([]byte, 24)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"sub": strings.ToLower(c.ID), "aud": c.Audience, "iat": now.Unix(), "exp": now.Add(tokenLife).Unix(),
		"jti": base64.RawURLEncoding.EncodeToString(nonce),
	}).SignedString(c.Key)
	if err != nil {
		return nil, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+path, body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Set("Accept", "application/octet-stream")
	r.Header.Set("Nodes-Agent-Token", token)
	res, err := c.HTTP.Do(r)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusOK {
		return res, nil
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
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
	return nil, refusal
}
