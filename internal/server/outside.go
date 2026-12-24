package server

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
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

// Outside are the two public addresses that a machine without a way to the private network joins with.
type Outside struct {
	// Join is this service at the public ingress, "" while the deployer names no public host.
	Join string
	// Files is where qits-artifacts has the script and the agent for everybody.
	Files string
	// HTTP sends no credential.
	HTTP *http.Client
}

// outsidePatience is for both questions together.
const outsidePatience = 5 * time.Second

// NewOutside is for the public host and port that the deployer names, or for none.
func NewOutside(domain, host, port string) Outside {
	o := Outside{Files: "https://public.qits." + domain + "/artifacts/public/cli", HTTP: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if host != "" && port != "" {
		o.Join = "https://" + net.JoinHostPort(host, port)
	}
	return o
}

// ready asks both addresses as the new machine will, and refuses when one is not there.
func (o Outside) ready(ctx context.Context) error {
	const advice = "Without `outside` the invite works at the private address"
	if o.Join == "" {
		return nodes.NotOutside("a machine outside cannot join yet: this service has no public address. " + advice)
	}
	ctx, cancel := context.WithTimeout(ctx, outsidePatience)
	defer cancel()
	files := make(chan error, 1)
	go func() { files <- o.script(ctx) }()
	join, script := o.join(ctx), <-files
	switch {
	case join != nil:
		return nodes.NotOutside("a machine outside cannot join now: %s/join does not lead to this service (%v). %s", o.Join, join, advice)
	case script != nil:
		return nodes.NotOutside("a machine outside cannot join now: the script is not at %s (%v). %s", o.scriptURL(), script, advice)
	}
	return nil
}

func (o Outside) scriptURL() string { return o.Files + "/nodes-join/latest" }

// join makes a join without a token. This service refuses it with a code, which the public ingress never has.
func (o Outside) join(ctx context.Context) error {
	status, body, err := o.ask(ctx, http.MethodPost, o.Join+PublicPrefix, "{}")
	if err != nil {
		return err
	}
	var refusal struct{ Code string }
	if json.Unmarshal(body, &refusal) != nil || refusal.Code == "" || status >= http.StatusInternalServerError {
		return fmt.Errorf("the answer is %d", status)
	}
	return nil
}

func (o Outside) script(ctx context.Context) error {
	status, _, err := o.ask(ctx, http.MethodHead, o.scriptURL(), "")
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("the answer is %d", status)
	}
	return err
}

func (o Outside) ask(ctx context.Context, method, at, body string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, at, bytes.NewReader([]byte(body)))
	if err != nil {
		return 0, nil, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := o.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, errors.New("no answer in time")
		}
		if u := new(url.Error); errors.As(err, &u) {
			err = u.Err // the message names the address already
		}
		return 0, nil, err
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	return res.StatusCode, answer, err
}
