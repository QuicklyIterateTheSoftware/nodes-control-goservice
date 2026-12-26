package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// Another process of the node calls the control service as the agent does: with its key, and through a node that the agent
// has a path to. It leaves the state alone.
func TestAnotherProcessCallsAsTheNode(t *testing.T) {
	raw, err := os.ReadFile("testdata/oldest-state.json")
	if err != nil {
		t.Fatal(err)
	}
	dir, runtime := t.TempDir(), t.TempDir()
	if _, err := LoadIdentity(dir); !errors.Is(err, ErrNotJoined) {
		t.Errorf("without a state: %v", err)
	}
	fresh, _ := newState("https://nodes.example.org")
	_ = fresh.Save(dir)
	if _, err := LoadIdentity(dir); !errors.Is(err, ErrNotJoined) {
		t.Errorf("before the answer to the join: %v", err)
	}
	_ = os.WriteFile(File(dir), []byte("{"), 0o600)
	if _, err := LoadIdentity(dir); err == nil || errors.Is(err, ErrNotJoined) {
		t.Errorf("a damaged state: %v", err)
	}
	_ = os.WriteFile(File(dir), raw, 0o600)
	id, err := LoadIdentity(dir)
	if err != nil || id.Name != "laptop" || len(id.Addresses) != 1 {
		t.Fatalf("%v", err)
	}
	state, _ := Load(dir)
	for name, change := range map[string]func(*State){
		"another key": func(s *State) { s.Signing = make([]byte, 32) }, "another service": func(s *State) { s.URL = "https://nodes.example.net" },
		"another audience": func(s *State) { s.Audience = "x" }, "": func(s *State) { s.Port, s.Results = 1, nil },
	} {
		other := *state
		change(&other)
		at := t.TempDir()
		_ = other.Save(at)
		if o, err := LoadIdentity(at); err != nil || id.Same(o) != (name == "") {
			t.Errorf("%s: %v, the same: %t", name, err, id.Same(o))
		}
	}

	now := time.Now()
	l, _ := state.list()
	peer := l.Peers[0]
	status := func(way string, at time.Time) {
		raw, _ := json.Marshal(Status{Paths: []control.Path{{Peer: peer.ID, Way: way}}, WrittenAt: at})
		_ = os.WriteFile(StatusFile(runtime), raw, 0o600)
	}
	reached := func(want ...netip.Addr) {
		t.Helper()
		if got := Reached(dir, runtime, now); !slices.Equal(got, want) {
			t.Errorf("reached: %v, not %v", got, want)
		}
	}
	var all []netip.Addr
	for _, p := range l.Peers {
		all = append(all, p.Addr)
	}
	reached(all...) // there is no status
	status(control.WayNone, now)
	reached()
	status(control.WayNone, now.Add(-time.Hour))
	reached(all...)
	status(control.WayGateway, now)
	reached(peer.Addr)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := jwt.MapClaims{}
		if _, err := jwt.ParseWithClaims(r.Header.Get("Nodes-Agent-Token"), claims, func(*jwt.Token) (any, error) { return ed25519.NewKeyFromSeed(state.Signing).Public(), nil }); err != nil || claims["sub"] != id.ID {
			t.Errorf("%v %v", err, claims)
		}
		fmt.Fprint(w, `{"inspect":[]}`)
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	id.url = "https://example.com" // the certificate's
	c := id.Client(Calling{
		Outside: Outside{
			Roots:  srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
			Lookup: func(context.Context, string, string) ([]netip.Addr, error) { return nil, errors.New("no DNS") },
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != fmt.Sprintf("%s:%d", peer.Addr, control.ForwardPort) {
					return nil, errors.New("no route to " + address)
				}
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			},
		},
		Addresses: id.Addresses, Through: func() []netip.Addr { return Reached(dir, runtime, now) },
	})
	if _, err := c.PutContainers(t.Context(), control.ContainersReport{}); err != nil {
		t.Error(err)
	}
	if after, _ := os.ReadFile(File(dir)); string(after) != string(raw) {
		t.Error("the state was written")
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*")); len(files) != 1 {
		t.Errorf("%q", files)
	}
}
