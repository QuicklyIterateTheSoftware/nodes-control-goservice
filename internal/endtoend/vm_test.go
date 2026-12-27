package endtoend

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// TestTheVirtualMachines is the control service for the two machines of docs/trials/vm-trial.sh, which starts it: sharer shares a network of its
// Docker, and user uses it. They cannot be told anything, so they write lines into their logs in the directory NODES_VM, and each step here waits
// for one of them.
func TestTheVirtualMachines(t *testing.T) {
	dir := os.Getenv("NODES_VM")
	if dir == "" {
		t.Skip("docs/trials/vm-trial.sh runs this")
	}
	e := testkit.StartLimited(t, server.NewLimits())
	e.Clock.Set(time.Now())
	e.Nodes.Now, e.Nodes.Random = time.Now, rand.Reader
	e.Sync(t, "user", "sharer")

	// The way in: TLS for the name that the agents know.
	to, err := url.Parse(e.URL)
	if err != nil {
		t.Fatal(err)
	}
	certificate := agenttest.Certificate(t, "nodes."+testkit.Domain)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/v2/", registry(t, filepath.Join(dir, "programs", "web")))
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(to) }, FlushInterval: -1}
	mux.Handle("/", proxy)
	srv := &http.Server{Handler: mux, TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	defer srv.Close()

	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path+".new", []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}
	write("ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]})))
	for _, node := range []string{"user", "sharer"} {
		write("token-"+node, e.Token(t, node)+"\n")
	}
	write("port", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)) // the last one: the machines start now

	until := func(what string, is func() bool) {
		t.Helper()
		for end := time.Now().Add(12 * time.Minute); !is(); time.Sleep(time.Second) {
			if time.Now().After(end) {
				_, _, raw := e.Call(t, testkit.Admin, "GET", "/nodes/api/shares", nil)
				t.Fatalf("not so: %s. The shares: %s", what, raw)
			}
			if _, err := os.Stat(filepath.Join(dir, "over")); err == nil {
				t.Fatalf("the machines have ended before this: %s", what)
			}
			for _, node := range []string{"user", "sharer"} {
				if raw, _ := os.ReadFile(filepath.Join(dir, node+".log")); strings.Contains(string(raw), "VM: FAIL") {
					t.Fatalf("%s has failed before this: %s", node, what)
				}
			}
		}
		t.Log(time.Now().UTC().Format(time.TimeOnly), what)
	}
	said := func(node, line string) {
		t.Helper()
		until(node+" says: "+line, func() bool {
			raw, _ := os.ReadFile(filepath.Join(dir, node+".log"))
			return strings.Contains(string(raw), "VM: "+line)
		})
	}
	type useView struct {
		Setting, Trial string
		State, Problem *string
	}
	var last string
	view := func() (state string, u useView) {
		var out struct {
			Shares []struct {
				State *string
				Uses  []useView
			}
		}
		e.Must(t, testkit.Admin, "GET", "/nodes/api/shares", nil, &out)
		if raw, _ := json.Marshal(out); string(raw) != last {
			last = string(raw)
			t.Log(time.Now().UTC().Format(time.TimeOnly), last)
		}
		if len(out.Shares) == 1 && out.Shares[0].State != nil {
			state = *out.Shares[0].State
		}
		if len(out.Shares) == 1 && len(out.Shares[0].Uses) == 1 {
			u = out.Shares[0].Uses[0]
		}
		return state, u
	}
	is := func(state string) func() bool {
		return func() bool { _, u := view(); return u.State != nil && *u.State == state }
	}
	use := func(state string) {
		t.Helper()
		e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/user/shares/sharer", map[string]any{"state": state}, nil)
	}

	said("sharer", "the swarm is there")
	const shop = "/nodes/api/services/0190a0a0-0000-7000-8000-000000000001"
	until("the control service takes the service", func() bool {
		status, _, _ := e.Call(t, testkit.Admin, "PUT", shop, definition("shop", "nodes."+testkit.Domain+"/web:1", "d1", map[string]any{"swarm": "sharer",
			"networks": []any{map[string]any{"name": "shop", "create": map[string]any{"subnet": "172.16.32.0/24"}}}}))
		return status == http.StatusOK || status == http.StatusCreated
	})
	until("the agent has made the network and the service, at the first try", func() bool {
		var s deployed
		e.Must(t, testkit.Admin, "GET", shop, nil, &s)
		if s.Result != nil && s.Result.Outcome == "failed" {
			t.Fatalf("%s: %s", text(s.Result.Reason), text(s.Result.Problem))
		}
		return s.Result != nil && s.Result.Outcome == "healthy"
	})
	said("sharer", "the network is there")
	// There is no gateway here, through which they would find each other.
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/direct-connections/user/sharer", map[string]any{"address": "192.168.77.2"}, nil)
	until("the control service knows the network", func() bool {
		status, _, _ := e.Call(t, testkit.Admin, "PUT", "/nodes/api/nodes/sharer/share", map[string]any{"network": "shop", "subnet": "172.16.32.0/24"})
		return status == http.StatusOK || status == http.StatusCreated
	})
	until("the share works", func() bool { state, _ := view(); return state == "working" })

	said("user", "ready for a use")
	use("trial")
	said("user", "the agent hung during the trial, and the routes went")
	until("the first trial is over", is("expired"))

	use("trial")
	until("the second trial has passed", is("passed"))
	use("on")
	until("the use is on", is("on"))
	said("user", "the agent hung while the use was on, and the routes came back")
	until("the use is on again", is("on"))
	use("off")
	said("user", "the routes are gone")
	said("sharer", "done")
}

// registry has one image, web:1, with one program in it.
func registry(t *testing.T, program string) http.Handler {
	t.Helper()
	content, err := os.ReadFile(program)
	if err != nil {
		t.Fatal(err)
	}
	var layer bytes.Buffer
	w := tar.NewWriter(&layer)
	if err := w.WriteHeader(&tar.Header{Name: "web", Mode: 0o755, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	const kind = "application/vnd.docker.distribution.manifest.v2+json"
	digest := func(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }
	config := fmt.Appendf(nil, `{"architecture":"amd64","os":"linux","config":{"Entrypoint":["/web"]},"rootfs":{"type":"layers","diff_ids":[%q]}}`, digest(layer.Bytes()))
	manifest := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.docker.container.image.v1+json","size":%d,"digest":%q},`+
		`"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar","size":%d,"digest":%q}]}`, kind, len(config), digest(config), layer.Len(), digest(layer.Bytes()))
	has := map[string][]byte{"1": manifest}
	for _, b := range [][]byte{manifest, config, layer.Bytes()} {
		has[digest(b)] = b
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			return
		}
		b, ok := has[path.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", kind)
		}
		w.Header().Set("Docker-Content-Digest", digest(b))
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
	})
}
