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
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

// Outside is the public host that a machine without a way to the private network joins at, and downloads the script
// and the agent from.
type Outside struct {
	// Join is this service at the public ingress, "" while the deployer names no public host.
	Join string
	// Files is where the script and the agent are there: the public ingress gives them out only with a download key.
	Files string
	// HTTP sends no credential.
	HTTP *http.Client
}

// outsidePatience is for the question.
const outsidePatience = 5 * time.Second

// NewOutside is for the public host and port that the deployer names, or for none.
func NewOutside(host, port string) Outside {
	o := Outside{HTTP: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if host != "" && port != "" {
		// 443 is left out: https says it, and people read and paste this address.
		o.Join = "https://" + strings.TrimSuffix(net.JoinHostPort(host, port), ":443")
		o.Files = o.Join + PublicPrefix
	}
	return o
}

// ready asks the public host as the new machine will, and refuses when it does not lead to this service. The script and
// the agent are this service's own, behind the same registration, so a join that arrives says that they do too.
func (o Outside) ready(ctx context.Context) error {
	const advice = "Without `outside` the invite works at the private address"
	if o.Join == "" {
		return nodes.NotOutside("a machine outside cannot join yet: this service has no public address. " + advice)
	}
	ctx, cancel := context.WithTimeout(ctx, outsidePatience)
	defer cancel()
	if err := o.join(ctx); err != nil {
		return nodes.NotOutside("a machine outside cannot join now: %s/join does not lead to this service (%v). %s", o.Join, err, advice)
	}
	return nil
}

func (o Outside) scriptURL() string { return o.Files + "/sh" }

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
