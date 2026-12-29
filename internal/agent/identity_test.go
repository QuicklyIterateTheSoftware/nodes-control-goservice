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
	"sync"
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
	dir, runtime, cfg := t.TempDir(), t.TempDir(), t.TempDir()
	ctrl := ControlFile(cfg)
	if _, err := LoadIdentity(dir, ctrl); !errors.Is(err, ErrNotJoined) {
		t.Errorf("without a state: %v", err)
	}
	if _, err := os.Stat(ctrl); err == nil {
		t.Error("control file was created before join")
	}
	fresh, _ := newState("https://nodes.example.org")
	_ = fresh.Save(dir)
	if _, err := LoadIdentity(dir, ctrl); !errors.Is(err, ErrNotJoined) {
		t.Errorf("before the answer to the join: %v", err)
	}
	if _, err := os.Stat(ctrl); err == nil {
		t.Error("control file was created for half-joined state")
	}
	_ = os.WriteFile(File(dir), []byte("{"), 0o600)
	if _, err := LoadIdentity(dir, ctrl); err == nil || errors.Is(err, ErrNotJoined) {
		t.Errorf("a damaged state: %v", err)
	}
	_ = os.WriteFile(File(dir), raw, 0o600)
	id, err := LoadIdentity(dir, ctrl)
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
		if o, err := LoadIdentity(at, ControlFile(t.TempDir())); err != nil || id.Same(o) != (name == "") {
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

// Once control.json exists — whether written by join or migrated once from state.json — a changed URL or Audience
// in state.json has no effect on root processes.
func TestControlFileIgnoresTamperedState(t *testing.T) {
	raw, err := os.ReadFile("testdata/oldest-state.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"migrated once", "written by SaveControl"} {
		t.Run(mode, func(t *testing.T) {
			stateDir, cfgDir := t.TempDir(), t.TempDir()
			ctrlPath := ControlFile(cfgDir)
			if err := os.WriteFile(File(stateDir), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			wantURL := "https://nodes.example.org"
			wantAud := "nodes-control.example.org"
			if mode == "written by SaveControl" {
				wantURL = "https://nodes.trusted.example"
				wantAud = "nodes-control.trusted.example"
				if err := SaveControl(ctrlPath, "https://nodes.public.trusted.example", ""); err != nil {
					t.Fatal(err)
				}
			}
			first, err := LoadIdentity(stateDir, ctrlPath)
			if err != nil {
				t.Fatal(err)
			}
			if first.url != wantURL || first.audience != wantAud {
				t.Fatalf("first identity: url=%q audience=%q, want %q / %q", first.url, first.audience, wantURL, wantAud)
			}
			// Now the unprivileged network process tampers with URL and Audience in state.json.
			st, err := Load(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			st.URL = "https://nodes.attacker.example"
			st.Audience = "attacker.example"
			if err := st.Save(stateDir); err != nil {
				t.Fatal(err)
			}
			after, err := LoadIdentity(stateDir, ctrlPath)
			if err != nil {
				t.Fatal(err)
			}
			if after.url != wantURL || after.audience != wantAud || !first.Same(after) {
				t.Fatalf("tampered state took effect: url=%q audience=%q (want %q / %q)", after.url, after.audience, wantURL, wantAud)
			}
		})
	}
}

// Damaged, symlinked, or empty control file paths fail closed and never fall back to state.json.
func TestControlFileErrorsNeverFallBackToState(t *testing.T) {
	raw, err := os.ReadFile("testdata/oldest-state.json")
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	if err := os.WriteFile(File(stateDir), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIdentity(stateDir, ""); err == nil {
		t.Error("empty controlFile accepted by LoadIdentity")
	}
	if _, err := EnsureControl(stateDir, ""); err == nil {
		t.Error("empty controlFile accepted by EnsureControl")
	}
	if _, err := LoadControl(""); err == nil {
		t.Error("empty path accepted by LoadControl")
	}
	if err := SaveControl("", "https://nodes.example.org", ""); err == nil {
		t.Error("empty path accepted by SaveControl")
	}
	if err := SaveControl(ControlFile(t.TempDir()), "http://nodes.example.org", ""); err == nil {
		t.Error("non-https URL accepted by SaveControl")
	}

	cases := map[string]func(path string){
		"corrupt json":  func(p string) { _ = os.WriteFile(p, []byte("{"), 0o600) },
		"wrong version": func(p string) { _ = os.WriteFile(p, []byte(`{"version":2,"url":"https://nodes.example.org"}`), 0o600) },
		"bad url":       func(p string) { _ = os.WriteFile(p, []byte(`{"version":1,"url":"http://nodes.example.org"}`), 0o600) },
		"symlink to valid": func(p string) {
			target := filepath.Join(t.TempDir(), "other.json")
			_ = os.WriteFile(target, []byte(`{"version":1,"url":"https://nodes.attacker.example"}`), 0o600)
			_ = os.Symlink(target, p)
		},
		"dangling symlink": func(p string) { _ = os.Symlink(filepath.Join(t.TempDir(), "missing"), p) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			ctrlPath := ControlFile(t.TempDir())
			setup(ctrlPath)
			if _, err := EnsureControl(stateDir, ctrlPath); err == nil {
				t.Errorf("EnsureControl fell back to state.json for %s", name)
			}
			if _, err := LoadIdentity(stateDir, ctrlPath); err == nil {
				t.Errorf("LoadIdentity fell back to state.json for %s", name)
			}
		})
	}
}

// Concurrent root starts migrating an already-joined node race cleanly without corrupting or overwriting control.json.
func TestEnsureControlConcurrentMigration(t *testing.T) {
	raw, err := os.ReadFile("testdata/oldest-state.json")
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	if err := os.WriteFile(File(stateDir), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(t.TempDir(), "etc")
	ctrlPath := ControlFile(cfgDir)

	const workers = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]*Control, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			<-start
			results[i], errs[i] = EnsureControl(stateDir, ctrlPath)
		})
	}
	close(start)
	wg.Wait()

	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if results[i].URL != "https://nodes.example.org" || results[i].Version != 1 {
			t.Errorf("worker %d: unexpected control %+v", i, results[i])
		}
	}
	if entries, _ := os.ReadDir(cfgDir); len(entries) != 1 {
		t.Errorf("leftover files in config dir: %v", entries)
	}
}
