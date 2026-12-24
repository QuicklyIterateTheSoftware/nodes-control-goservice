package agent_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

func (p *place) called(address string) bool {
	_, ok := p.seen.LoadAndDelete(address)
	return ok
}

// A node that joined through the old tunnel goes on without it, over the public address, and goes back when it can.
func TestANodeLosesTheWayItJoinedBy(t *testing.T) {
	p := newPlace(t, "laptop", "nas")
	laptop := p.box("laptop", "192.168.1.20", "198.51.100.1")
	laptop.join() // at the private address
	laptop.on()
	eventually(t, "the first contact", 20*time.Second, func() bool { return laptop.status().Service == "ok" })
	if p.called(outside) || laptop.status().URL != service {
		t.Errorf("it uses %s although the private address works", laptop.status().URL)
	}
	laptop.off()

	// It starts again without the tunnel, with nothing but its state.
	p.noTunnel.Store(true)
	laptop.on()
	eventually(t, "contact over the public address", 20*time.Second, func() bool {
		st := laptop.status()
		return st.Service == "ok" && st.URL == outside
	})
	nas := p.box("nas", "192.168.1.5", "198.51.100.1")
	if _, err := agent.Join(t.Context(), agent.Joining{StateDir: nas.dir, URL: service, Token: p.Token(t, "nas"), HTTP: p.http()}); err == nil {
		t.Error("a join at the private address went outside")
	}
	if _, err := agent.Join(t.Context(), agent.Joining{StateDir: nas.dir, URL: outside, Token: p.Token(t, "nas"), HTTP: p.http()}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a change over the public address", 20*time.Second, func() bool { return len(laptop.status().Names) == 2 })
	eventually(t, "a report over the public address", 40*time.Second, func() bool {
		var n int
		err := p.Pool.QueryRow(t.Context(), "SELECT count(*) FROM node WHERE reported_at IS NOT NULL").Scan(&n)
		return err == nil && n == 1
	})
	if laptop.log.String() == "" || strings.Contains(laptop.log.String(), "does not answer") {
		t.Errorf("a change of the address is no failure:\n%s", laptop.log)
	}

	p.noTunnel.Store(false)
	port := 80
	eventually(t, "the private address again", 40*time.Second, func() bool {
		port++ // a change ends the wait there
		p.ports("nas", fmt.Sprintf(`{"protocol":"tcp","port":%d}`, port))
		time.Sleep(time.Second)
		return laptop.status().URL == service
	})

	// Without either it is down, and says why.
	p.noTunnel.Store(true)
	p.noIngress.Store(true)
	laptop.off()
	laptop.on()
	eventually(t, "both are down", 20*time.Second, func() bool {
		s := laptop.status().Service
		return strings.Contains(s, "i/o timeout") && strings.Contains(s, "503")
	})
	p.noIngress.Store(false)
	eventually(t, "contact again", 30*time.Second, func() bool { return laptop.status().Service == "ok" })
}

// A machine without any tunnel joins and runs at the public address.
func TestAMachineWithoutATunnel(t *testing.T) {
	p := newPlace(t, "laptop")
	p.noTunnel.Store(true)
	b := p.box("laptop", "192.168.1.20", "198.51.100.1")
	token := p.Token(t, "laptop")
	if _, err := agent.Join(t.Context(), agent.Joining{StateDir: b.dir, URL: outside, Token: token, HTTP: p.http()}); err != nil {
		t.Fatal(err)
	}
	if p.called(service) {
		t.Error("the token went to the private address, too, although the public one answers")
	}
	if _, err := agent.Join(t.Context(), agent.Joining{StateDir: b.dir, URL: outside, Token: "qits_node_" + strings.Repeat("x", 43) + token[strings.Index(token, "."):], HTTP: p.http()}); !control.Is(err, 403, control.TokenRefused) || p.called(service) {
		t.Errorf("a refusal is an answer: %v", err)
	}
	p.noTunnel.Store(false)
	// A line with the private address works as well: with the same token, and the same keys.
	if _, err := agent.Join(t.Context(), agent.Joining{StateDir: b.dir, URL: service, Token: token, HTTP: p.http()}); err != nil {
		t.Error(err)
	}
}

// A public ingress in wrong hands can say nothing to an agent: not a list, not a refusal, not the time, not an answer
// of before. It can only be silent.
func TestAHostileIngress(t *testing.T) {
	p := newPlace(t, "laptop", "nas")
	b := p.box("laptop", "192.168.1.20", "198.51.100.1")
	id := b.join().Self.ID
	state, err := agent.Load(b.dir)
	if err != nil {
		t.Fatal(err)
	}
	p.noTunnel.Store(true)
	client := func() *control.Client {
		c := &control.Client{Base: outside, Audience: state.Audience, HTTP: p.http(), Now: p.Clock.Now, ID: id, Key: ed25519.NewKeyFromSeed(state.Signing)}
		c.Trust(state.ServiceKey)
		return c
	}
	raw, tag, err := client().Peers(t.Context(), "", 0)
	if err != nil || raw == nil {
		t.Fatal(err)
	}
	forged := bytes.Replace(raw, []byte(`"allowedPorts":[]`), []byte(`"allowedPorts":[{"protocol":"tcp","port":22}]`), 1)
	if bytes.Equal(forged, raw) {
		t.Fatalf("nothing forged in %s", raw)
	}
	says := func(status int, body []byte) func(*http.Response) {
		return func(res *http.Response) { res.StatusCode, res.Body = status, io.NopCloser(bytes.NewReader(body)) }
	}
	future, _ := json.Marshal(map[string]any{"code": "clock-skew", "message": "x", "serverTime": p.Clock.Now().Add(300 * 24 * time.Hour)})
	var before *http.Response
	for what, change := range map[string]func(*http.Response){
		"another list":   says(200, forged),
		"a time to come": says(401, future),
		"a refusal":      says(401, []byte(`{"code":"agent-refused","message":"x"}`)),
		"nothing new":    func(res *http.Response) { says(304, nil)(res) },
		"another ETag":   func(res *http.Response) { res.Header.Set("ETag", `"9"`) },
		"no signature":   func(res *http.Response) { res.Header.Del("Answer-Signature") },
		"a key of its own": func(res *http.Response) {
			res.Header.Del("Answer-Signature")
			res.Header.Set("Nodes-Service-Key", strings.Repeat("A", 43))
		},
		"the answer to another request": func(res *http.Response) {
			r, _ := http.NewRequest("GET", p.public+"/nodes/api/agent/peers", nil)
			r.Header.Set("Nodes-Agent-Token", p.Bound(t, id, "x", "GET", "/nodes/api/agent/peers", "")[1])
			if before == nil {
				before, _ = http.DefaultTransport.RoundTrip(r)
			}
			*res = *before
		},
	} {
		p.between.Store(&change)
		c := client()
		got, _, err := c.Peers(t.Context(), "", 0)
		var refusal *control.Refusal
		if err == nil || got != nil || errors.As(err, &refusal) || c.Skew() != 0 || !c.ServiceKey().Equal(ed25519.PublicKey(state.ServiceKey)) {
			t.Errorf("%s: the agent believes it: %s %v, skew %s", what, got, err, c.Skew())
		}
	}
	p.between.Store(nil)
	// The ingress asks with the ETag of the newest list for an agent that has an older one.
	ahead := client()
	ahead.HTTP = &http.Client{Transport: asking{p, tag}}
	if got, _, err := ahead.Peers(t.Context(), `"0-old"`, 0); err == nil {
		t.Errorf("a newer list is kept back, and the agent does not see it: %s", got)
	}
	// It takes the token to another call, or changes the body, and gets a refusal that is genuine.
	for what, change := range map[string]func(*http.Request){
		"another call": func(r *http.Request) {
			if r.Method == "PUT" {
				r.Method, r.URL.Path, r.Body, r.ContentLength = "GET", "/nodes/api/agent/peers", http.NoBody, 0
				return
			}
			r.Method, r.URL.Path, r.Body, r.ContentLength = "PUT", "/nodes/api/agent/report", io.NopCloser(strings.NewReader("{}")), 2
		},
		"another body": func(r *http.Request) { r.Body, r.ContentLength = io.NopCloser(strings.NewReader("{}")), 2 },
		"no body":      func(r *http.Request) { r.Body, r.ContentLength = http.NoBody, 0 },
	} {
		c := client()
		var status int
		c.HTTP = &http.Client{Transport: rewriting{p, change, &status}}
		errs := []error{c.Report(t.Context(), control.Report{AgentVersion: "dev", Port: 1, Addresses: []control.ReportedAddress{}, Paths: []control.Path{}})}
		if status != 401 {
			t.Errorf("%s: the service answered %d", what, status)
		}
		if what == "another call" {
			_, _, err := c.Peers(t.Context(), "", 0)
			errs = append(errs, err)
		}
		for _, err := range errs {
			var refusal *control.Refusal
			if err == nil || errors.As(err, &refusal) {
				t.Errorf("%s: the agent believes %v", what, err)
			}
		}
	}
	if got, _, err := client().Peers(t.Context(), tag, 0); err != nil || got != nil {
		t.Errorf("nothing new: %s %v", got, err)
	}
	p.Clock.Add(time.Hour)
	late := client()
	slow := p.Clock.Now().Add(-time.Hour)
	late.Now = func() time.Time { return slow }
	if _, _, err := late.Peers(t.Context(), "", 0); err != nil || late.Skew() < 59*time.Minute {
		t.Errorf("the service's own word for the time: %v, skew %s", err, late.Skew())
	}

	// The same for a join.
	token := p.Token(t, "nas")
	secret, _, _ := strings.Cut(token, ".")
	join := func(token string) error {
		_, err := agent.Join(t.Context(), agent.Joining{StateDir: t.TempDir(), URL: outside, Token: token, HTTP: p.http()})
		return err
	}
	p.called(outside)
	for _, bad := range []string{secret, secret + ".", token[:len(token)-1], secret + "." + token} {
		if err := join(bad); err == nil || p.called(outside) {
			t.Errorf("a token without the whole key goes out: %v", err)
		}
	}
	change := says(200, raw)
	p.between.Store(&change)
	if err := join(token); err == nil {
		t.Error("a join believes the ingress")
	}
}

// An agent of before has no key. It takes it at the private address, and until then it does not go outside.
func TestAnAgentWithoutTheKey(t *testing.T) {
	p := newPlace(t, "laptop")
	b := p.box("laptop", "192.168.1.20", "198.51.100.1")
	b.join()
	forget := func() {
		file := b.dir + "/state.json"
		raw, err := os.ReadFile(file)
		var s map[string]any
		if err != nil || json.Unmarshal(raw, &s) != nil || s["serviceKey"] == nil {
			t.Fatalf("%v %s", err, raw)
		}
		delete(s, "serviceKey")
		raw, _ = json.Marshal(s)
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	forget()
	p.called(outside)
	p.noTunnel.Store(true)
	b.on()
	eventually(t, "it is down", 20*time.Second, func() bool { return strings.Contains(b.status().Service, "i/o timeout") })
	time.Sleep(3 * time.Second)
	if p.called(outside) {
		t.Error("it goes outside without the key")
	}
	p.noTunnel.Store(false)
	eventually(t, "contact", 40*time.Second, func() bool { return b.status().Service == "ok" })
	p.noTunnel.Store(true)
	b.off()
	b.on()
	eventually(t, "contact outside", 40*time.Second, func() bool { st := b.status(); return st.Service == "ok" && st.URL == outside })

	// Another key of the service holds at the private address only.
	known := func() string {
		s, err := agent.Load(b.dir)
		if err != nil {
			t.Fatal(err)
		}
		return string(s.ServiceKey)
	}
	first := known()
	p.Exec(t, "DELETE FROM service_key")
	eventually(t, "the new key is not believed outside", 30*time.Second, func() bool { return strings.Contains(b.status().Service, "not signed") })
	p.noTunnel.Store(false)
	b.off() // the pause has grown long by now
	b.on()
	eventually(t, "the new key inside", 40*time.Second, func() bool { return known() != first })
	p.noTunnel.Store(true)
	b.off()
	b.on()
	eventually(t, "and then outside, after a start too", 40*time.Second, func() bool { st := b.status(); return st.Service == "ok" && st.URL == outside })
}

type asking struct {
	http.RoundTripper
	tag string
}

func (a asking) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("If-None-Match", a.tag)
	return a.RoundTripper.RoundTrip(r)
}

type rewriting struct {
	http.RoundTripper
	change func(*http.Request)
	status *int
}

func (x rewriting) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	x.change(r)
	res, err := x.RoundTripper.RoundTrip(r)
	if err == nil {
		*x.status = res.StatusCode
	}
	return res, err
}

// The address as somebody typed it, now or in a state from before, is the public one all the same.
func TestCapitalLettersInTheAddress(t *testing.T) {
	p := newPlace(t, "laptop")
	b := p.box("laptop", "192.168.1.20", "198.51.100.1")
	typed := strings.Replace(outside, "nodes.public", "Nodes.PUBLIC", 1)
	token := p.Token(t, "laptop")
	secret, _, _ := strings.Cut(token, ".")
	if _, err := agent.Join(t.Context(), agent.Joining{StateDir: b.dir, URL: typed, Token: secret, HTTP: p.http()}); err == nil || p.called(outside) {
		t.Errorf("a join without the key: %v", err)
	}
	if _, err := agent.Join(t.Context(), agent.Joining{StateDir: b.dir, URL: typed + "/", Token: token, HTTP: p.http()}); err != nil {
		t.Fatal(err)
	}
	s, err := agent.Load(b.dir)
	if err != nil || s.URL != outside {
		t.Fatalf("%v, saved as %s", err, s.URL)
	}
	s.URL, s.Audience = typed, "Nodes-Control.Example.org."
	if err := s.Save(b.dir); err != nil {
		t.Fatal(err)
	}
	if s, err = agent.Load(b.dir); err != nil || s.URL != outside || s.Audience != "nodes-control.example.org" {
		t.Errorf("%v, read as %s for %s", err, s.URL, s.Audience)
	}
}
