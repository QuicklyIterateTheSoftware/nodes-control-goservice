// Package idp makes and ends clients at qits-idp for programs that this service starts elsewhere.
package idp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

const (
	maxAnswer = 1 << 20
	// nodeMirror is the kind of client that qits-idp gives the rights of a mirror.
	nodeMirror = "node-mirror"
)

// Client calls qits-idp as this service's own client, which is all that these operations take.
type Client struct {
	// Base is qits-idp with its path prefix: https://idp.qits.<domain>/idp.
	Base       string
	ID, Secret string
	HTTP       *http.Client
}

// Commission makes a client for the mirror of a node.
func (c *Client) Commission(ctx context.Context, node string) (id, secret string, err error) {
	body, err := json.Marshal(map[string]string{"contextKind": nodeMirror, "contextId": node})
	if err != nil {
		return "", "", err
	}
	status, answer, err := c.call(ctx, http.MethodPost, "/api/clients", body)
	if err != nil {
		return "", "", err
	}
	var made struct{ ClientID, Secret string }
	if status != http.StatusCreated || json.Unmarshal(answer, &made) != nil || made.ClientID == "" || made.Secret == "" {
		return "", "", fmt.Errorf("qits-idp made no client: it answered %d", status) // never the answer, which may have the secret
	}
	return made.ClientID, made.Secret, nil
}

// Decommission ends a client that Commission has made. It is fine when that is gone already.
func (c *Client) Decommission(ctx context.Context, id string) error {
	status, _, err := c.call(ctx, http.MethodDelete, "/api/clients/"+url.PathEscape(id), nil)
	if err == nil && status != http.StatusNoContent && status != http.StatusNotFound {
		err = fmt.Errorf("qits-idp did not end the client %s: it answered %d", id, status)
	}
	return err
}

func (c *Client) call(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	if c.ID == "" || c.Secret == "" {
		return 0, nil, errors.New("this service has no client at qits-idp")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.SetBasicAuth(c.ID, c.Secret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("qits-idp did not answer: %w", err)
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	return res.StatusCode, answer, err
}
