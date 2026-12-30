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
	// Pauses are those before each question whether the public host is open.
	Pauses []time.Duration
}

// How long an invitation waits for the public address in all, and for one answer. The CLI waits 30 s.
const (
	outsidePatience = 15 * time.Second
	answerPatience  = 3 * time.Second
)

// askAfter are the pauses before each question. Not more: while the address is closed, the public ingress counts each as
// a refused key, and takes 10 a minute from one address.
var askAfter = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second, 4 * time.Second}

// NewOutside is for the public host and port that the deployer names, or for none.
func NewOutside(host, port string) Outside {
	o := Outside{Pauses: askAfter, HTTP: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if host != "" && port != "" {
		// 443 is left out: https says it, and people read and paste this address.
		o.Join = "https://" + strings.TrimSuffix(net.JoinHostPort(host, port), ":443")
		o.Files = o.Join + PublicPrefix
	}
	return o
}

const outsideAdvice = "Without `outside` the invite works at the private address"

// open waits until the public host answers as the new machine will ask, and refuses when it does not in time. key is a
// download key.
func (o Outside) open(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, outsidePatience)
	defer cancel()
	last := errors.New("no answer in time")
	for _, pause := range o.Pauses {
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
		if ctx.Err() != nil {
			break
		}
		if last = o.answers(ctx, key); last == nil {
			return nil
		}
	}
	return nodes.NotOutside("a machine outside cannot join now: %s/join did not open within %d seconds (%v). No token was made. %s",
		o.Join, int(outsidePatience.Seconds()), last, outsideAdvice)
}

// answers asks for a join and for the script. The public ingress routes all paths of this service or none, so the agent
// is there too.
func (o Outside) answers(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, answerPatience)
	defer cancel()
	if err := o.join(ctx); err != nil {
		return err
	}
	status, _, err := o.ask(ctx, http.MethodGet, o.scriptURL(), "", key)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("the answer is %d", status)
	}
	if err != nil {
		return fmt.Errorf("the join script: %w", err)
	}
	return nil
}

func (o Outside) scriptURL() string { return o.Files + "/sh" }

// join makes a join without a token. This service refuses it with a code, which the public ingress never has.
func (o Outside) join(ctx context.Context) error {
	status, body, err := o.ask(ctx, http.MethodPost, o.Join+PublicPrefix, "{}", "")
	if err != nil {
		return err
	}
	var refusal struct{ Code string }
	if json.Unmarshal(body, &refusal) != nil || refusal.Code == "" || status >= http.StatusInternalServerError {
		return fmt.Errorf("the answer is %d", status)
	}
	return nil
}

// ask sends the download key when there is one.
func (o Outside) ask(ctx context.Context, method, at, body, key string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, at, bytes.NewReader([]byte(body)))
	if err != nil {
		return 0, nil, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Qits-Key", key)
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
