// Package release reads Ed25519 daemon release-signing public keys from qits-release-service
// (qits-6018) so nodes-control can embed them in the public-endpoint installer (nodes-156).
package release

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

const maxKeysBody = 1 << 20

// Client calls qits-release-service with the service's bearer token.
type Client struct {
	Base string
	HTTP *http.Client
}

// DaemonSigningKeys returns the non-retired Ed25519 daemon release-signing public keys
// (44-character standard base64, active key first) from GET /release/api/signing-keys/daemon.
func (c *Client) DaemonSigningKeys(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/api/signing-keys/daemon", nil)
	if err != nil {
		return nil, err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("qits-release did not answer: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("qits-release answered %d", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxKeysBody+1))
	if err != nil {
		return nil, fmt.Errorf("qits-release answer cannot be read: %w", err)
	}
	if len(raw) > maxKeysBody {
		return nil, errors.New("qits-release answer is too large")
	}
	var dto struct {
		Keys []struct {
			PublicKey string `json:"publicKey"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &dto); err != nil {
		return nil, fmt.Errorf("qits-release answer is not valid JSON: %w", err)
	}
	if len(dto.Keys) == 0 {
		return nil, errors.New("qits-release has no daemon signing keys")
	}
	out := make([]string, 0, len(dto.Keys))
	for _, k := range dto.Keys {
		dec, err := base64.StdEncoding.Strict().DecodeString(k.PublicKey)
		if err != nil || len(dec) != ed25519.PublicKeySize || len(k.PublicKey) != 44 {
			return nil, fmt.Errorf("qits-release returned an invalid daemon signing key")
		}
		out = append(out, k.PublicKey)
	}
	return out, nil
}
