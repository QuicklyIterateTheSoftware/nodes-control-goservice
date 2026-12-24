package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// Joining is what Join needs.
type Joining struct {
	StateDir, URL, Token string
	// Audience is needed only when the URL does not say it.
	Audience string
	// HTTP is for tests; nil is the real thing.
	HTTP *http.Client
	// Before runs when the service has taken the join, right before the new state is saved: an agent that runs
	// meanwhile would write its own over it.
	Before func() error
}

// Join uses a join token and saves the state. A machine that has joined keeps what it has until the service has taken
// the new join, and it keeps its keys, so that its tunnels go on. Only keys that belong to another node, as after the
// copy of a machine, are replaced.
func Join(ctx context.Context, j Joining) (*control.List, error) {
	if err := checkURL(j.URL); err != nil {
		return nil, err
	}
	state, err := Load(j.StateDir)
	if errors.Is(err, fs.ErrPermission) {
		return nil, err
	}
	if j.HTTP == nil {
		j.HTTP = HTTPClient()
	}
	token, serviceKey, err := splitToken(j.Token)
	if err != nil {
		return nil, err
	}
	url := home(j.URL)
	c := &control.Client{Base: j.URL, HTTP: j.HTTP, Now: time.Now}
	for try := 0; ; try++ {
		if state == nil { // none yet, or a damaged one: this is how it is replaced
			state, err = newState(url)
			if err != nil {
				return nil, err
			}
			if joined, _ := Load(j.StateDir); joined == nil || len(joined.List) == 0 {
				// Saved before they are sent: when the answer is lost, the same join can be made again.
				if err := state.Save(j.StateDir); err != nil {
					return nil, err
				}
			}
		}
		wireguard, signing, err := state.publicKeys()
		if err != nil {
			return nil, err
		}
		raw, err := c.Join(ctx, token, serviceKey, wireguard, signing)
		if control.Is(err, http.StatusConflict, control.KeyInUse) && try == 0 {
			state = nil
			continue
		}
		if err != nil {
			return nil, err
		}
		l, err := control.ParseList(raw, wireguard)
		if err != nil {
			return nil, err
		}
		if j.Before != nil {
			if err := j.Before(); err != nil {
				return nil, err
			}
			if now, err := Load(j.StateDir); err == nil && string(now.WireGuard) == string(state.WireGuard) {
				state = now // with the port of the agent that ran
			}
		}
		if state.URL != url {
			state.Addresses = nil
		}
		state.Audience = j.Audience
		state.URL, state.List, state.ETag, state.Results, state.Token = url, raw, "", nil, tokenHash(j.Token)
		return l, state.Save(j.StateDir)
	}
}

// splitToken takes a join token apart: the secret, and the control service's public key after a dot. The key stays here.
func splitToken(token string) (secret string, key ed25519.PublicKey, err error) {
	secret, text, _ := strings.Cut(token, ".")
	key, err = base64.RawURLEncoding.Strict().DecodeString(text)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return "", nil, errors.New("the join token is not complete: copy all of it, or make a new one with `qits nodes invite`")
	}
	return secret, key, nil
}

func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return base64.RawStdEncoding.EncodeToString(h[:])
}

// JoinAtStart is for a container, which gets its token as a setting and finds it at every start: it joins when the
// token is another one than last time. It waits for a service that does not answer, but never when the machine has
// joined before: then the tunnels are more urgent, and the next start tries again.
func JoinAtStart(ctx context.Context, j Joining, log interface{ Warn(string, ...any) }) error {
	pause := time.Duration(0)
	for {
		state, err := Load(j.StateDir)
		joined := err == nil && len(state.List) > 0
		if joined && state.Token == tokenHash(j.Token) {
			return nil
		}
		_, err = Join(ctx, j)
		if err == nil {
			return nil
		}
		var refusal *control.Refusal
		final := errors.As(err, &refusal) && refusal.Status < 500 && refusal.Status != http.StatusTooManyRequests
		if joined {
			log.Warn("the join with the new token failed; the node starts as it was", "error", err)
			return nil
		}
		if final || ctx.Err() != nil {
			return err
		}
		log.Warn("the join did not work yet", "error", err)
		if !wait(ctx, pauseAfter(err, &pause)) {
			return ctx.Err()
		}
	}
}
