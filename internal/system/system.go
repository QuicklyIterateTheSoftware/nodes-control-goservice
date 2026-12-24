// Package system reads the targets of qits-system.
package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// maxAnswer bounds an answer: a target is about 2 KiB.
const maxAnswer = 8 << 20

// Target is what this service reads of a target.
type Target struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Client asks qits-system.
type Client struct {
	// Base is qits-system with its path prefix: https://system.qits.<domain>/system.
	Base string
	// HTTP sends the service's bearer.
	HTTP *http.Client
}

// Targets are all targets.
func (c *Client) Targets(ctx context.Context) ([]Target, error) {
	var out []Target
	found, err := c.get(ctx, "/api/targets", &out)
	if err == nil && !found {
		err = errors.New("qits-system has no list of targets")
	}
	if err == nil && out == nil {
		err = errors.New("qits-system's answer is no list of targets")
	}
	return out, err
}

// Exists reports whether there is a target with this id. Only qits-system's own 404 says no.
func (c *Client) Exists(ctx context.Context, id string) (bool, error) {
	var out Target
	found, err := c.get(ctx, "/api/targets/"+url.PathEscape(id), &out)
	if err == nil && found && out.ID != id {
		err = errors.New("qits-system answered for another target")
	}
	return found, err
}

// get reads path into out. A 404 with qits-system's error body is false.
func (c *Client) get(ctx context.Context, path string, out any) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return false, fmt.Errorf("qits-system did not answer: %w", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return false, fmt.Errorf("qits-system's answer broke off: %w", err)
	}
	if len(body) > maxAnswer {
		return false, errors.New("qits-system's answer is too large")
	}
	if res.StatusCode == http.StatusNotFound {
		var said struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &said) == nil && said.Message != "" {
			return false, nil
		}
	}
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("qits-system answered %d", res.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return false, fmt.Errorf("qits-system's answer cannot be read: %w", err)
	}
	return true, nil
}
