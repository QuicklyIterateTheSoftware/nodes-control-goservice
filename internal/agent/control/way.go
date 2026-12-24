package control

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The control service has two addresses with the same calls: https://nodes.<domain> in the platform's private network,
// and https://nodes.public.<domain>:8443 for everybody. An agent has got one of them with its join, and finds the other
// one here: so a node that joined through a tunnel goes on without it.
const (
	privateName = "nodes."
	publicName  = "nodes.public."
	publicPort  = "8443"
)

var hostName = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)*$`)

// Clean writes the address of a control service in its one form: https, the host in lower case without a dot at the end,
// and no port when it is https's own. Whether an answer needs a signature depends on the name, so there is no second way
// to write it: a host with other characters, which could be turned into this one later, is refused too.
func Clean(base string) (string, error) {
	wrong := errors.New("the control service is given as https://nodes.<domain> or https://nodes.public.<domain>:8443")
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", wrong
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if !hostName.MatchString(host) {
		return "", wrong
	}
	if u.Port() != "" {
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || port == 0 {
			return "", wrong
		}
		if port != 443 {
			host += ":" + strconv.FormatUint(port, 10)
		}
	}
	return "https://" + host, nil
}

// hostOf is the host of base in the form of Clean, whatever base looks like.
func hostOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return strings.TrimRight(strings.ToLower(u.Hostname()), ".")
}

// Public reports whether base is the public address.
func Public(base string) bool {
	return strings.HasPrefix(hostOf(base), publicName)
}

// Domain is the platform's, or empty when base is no address of the control service.
func Domain(base string) string {
	host := hostOf(base)
	if domain, ok := strings.CutPrefix(host, publicName); ok {
		return domain
	}
	domain, ok := strings.CutPrefix(host, privateName)
	if !ok {
		return ""
	}
	return domain
}

// OtherWay is the other address, or empty when base is none that has one.
func OtherWay(base string) string {
	u, err := url.Parse(base)
	domain := Domain(base)
	switch {
	case err != nil || domain == "":
		return ""
	case Public(base):
		return "https://" + privateName + domain
	case u.Port() != "" && u.Port() != "443":
		return "" // no address of a platform
	}
	return "https://" + publicName + domain + ":" + publicPort
}

// Names are the host names of base and of the other address.
func Names(base string) (names []string) {
	for _, way := range []string{base, OtherWay(base)} {
		if host := hostOf(way); host != "" {
			names = append(names, host)
		}
	}
	return names
}

// privateAgain is how often a client that uses the public address tries the private one, where it hears of a change at
// once.
const privateAgain = 10 * time.Minute

// Way is the address that worked last.
func (c *Client) Way() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.way == "" {
		c.way = c.Base
	}
	return c.way
}

// reach makes a call at the address that worked last, and at the other one when the control service does not answer
// there. An answer of the service itself counts, a refusal too: it is the same service. Without the service's key
// there is only the private address.
func (c *Client) reach(ctx context.Context, call func(base string) error) error {
	at := c.Way()
	other := OtherWay(at)
	if c.ServiceKey() == nil {
		switch {
		case !Public(at):
			return call(at)
		case other == "":
			return ErrNoKey
		}
		err := call(other)
		if answered(err) {
			c.settle(other)
		}
		return err
	}
	if other == "" {
		return call(at)
	}
	if Public(at) && c.dueAgain() {
		if err := call(other); answered(err) {
			c.settle(other)
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	first := call(at)
	if answered(first) || ctx.Err() != nil {
		return first
	}
	second := call(other)
	if answered(second) {
		c.settle(other)
		return second
	}
	return fmt.Errorf("%w; and at %s: %w", first, other, second)
}

func (c *Client) settle(way string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.way, c.tried = way, time.Now()
}

// dueAgain says that it is time to try the private address, once.
func (c *Client) dueAgain() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	again := c.PrivateAgain
	if again == 0 {
		again = privateAgain
	}
	if !c.tried.IsZero() && time.Since(c.tried) < again {
		return false
	}
	first := c.tried.IsZero() // it came with the public address
	c.tried = time.Now()
	return !first
}

// answered says that the control service itself answered. A proxy in between, the public ingress too, gives no code.
func answered(err error) bool {
	var refusal *Refusal
	return err == nil || errors.As(err, &refusal) && refusal.Code != ""
}
