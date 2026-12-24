package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"
	"gopkg.in/yaml.v3"

	"qits.wohlben.eu/nodes-control-goservice/docs"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// Every route of the service with every method, as an admin: six answer, all others are not there.
func TestWhatIsPublic(t *testing.T) {
	e := testkit.Start(t)
	e.URL = e.Public(t, nil)
	e.Sync(t, "laptop")
	var spec struct {
		Paths map[string]map[string]any
	}
	if err := yaml.Unmarshal(docs.OpenAPI, &spec); err != nil || len(spec.Paths) < 10 {
		t.Fatalf("%d paths, %v", len(spec.Paths), err)
	}
	paths := []string{"/", "/nodes", "/nodes/", "/nodes/q/health", "/nodes/q/health/ready", "/nodes/q/openapi", "/join/", "/join/x", "/join/sh/",
		"/join/nodes-agent", "/join/nodes-agent/", "/join/nodes-agent/linux-386", "/nodes/api/agent", "/nodes/api/agent/", "/nodes/api/agent/x",
		"/join/nodes-agent/linux-amd64", "/join/nodes-agent/linux-arm64", "/join/../nodes/api/nodes", "/nodes/api/agent/../nodes", "//join", "/JOIN", "/join/%73h/x"}
	for path := range spec.Paths {
		paths = append(paths, strings.NewReplacer("{platform}", "linux-amd64", "{node}", "laptop", "{caller}", "laptop", "{callee}", "laptop", "{suggestion}", testkit.ID(1)).Replace(path))
	}
	var open []string
	for _, path := range paths {
		for _, method := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "get", "TRACE"} {
			r, err := http.NewRequest(method, e.URL+path, strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("Authorization", "Bearer "+e.Bearer(t, testkit.Admin))
			res, err := http.DefaultTransport.RoundTrip(r)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if call := method + " " + path; res.StatusCode != 404 && !slices.Contains(open, call) {
				open = append(open, call)
			}
		}
	}
	slices.Sort(open)
	want := []string{"GET /join/nodes-agent/linux-amd64", "GET /join/nodes-agent/linux-arm64", "GET /join/sh", "GET /nodes/api/agent/peers",
		"POST /join", "PUT /nodes/api/agent/report"}
	if !slices.Equal(open, want) {
		t.Errorf("public are\n%s\nwant\n%s", strings.Join(open, "\n"), strings.Join(want, "\n"))
	}
}

// What the service registers is what the file declares.
func TestTheDeclaredEndpoints(t *testing.T) {
	raw, err := os.ReadFile("../../.config/qits/endpoints.yml")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Version   int
		Endpoints []map[string]string
	}
	if err := yaml.Unmarshal(raw, &file); err != nil || file.Version != 1 {
		t.Fatalf("%+v %v", file, err)
	}
	var declared []string
	for _, e := range file.Endpoints {
		if len(e) != 1 {
			t.Errorf("%v", e)
		}
		declared = append(declared, e["https"])
	}
	if !slices.Equal(declared, server.PublicPrefixes) {
		t.Errorf("declared %q, registered %q", declared, server.PublicPrefixes)
	}
}

// A machine joins from outside, and its agent works there. Nobody waits there.
func TestAMachineOutside(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "nas")
	token := e.Token(t, "laptop")
	e.URL = e.Public(t, server.NewLimits())
	res, script := fetch(t, e.URL+"/join/sh")
	if res.StatusCode != 200 || !strings.Contains(script, "join --url '"+testkit.PublicURL+"' --audience 'nodes-control."+testkit.Domain+"'") ||
		!strings.Contains(script, testkit.PublicURL+"/join/nodes-agent/$platform") || strings.Contains(script, "https://nodes."+testkit.Domain) {
		t.Errorf("%d %s", res.StatusCode, script)
	}
	e.Must(t, "", "POST", "/join", testkit.JoinBody(token, "laptop"), nil)
	const peers = "/nodes/api/agent/peers"
	_, header, _ := e.Call(t, "", "GET", peers, nil, e.Bound(t, testkit.ID(1), "laptop", "GET", peers, "")...)
	start := time.Now()
	status, _, _ := e.Call(t, "", "GET", peers, nil, e.Bound(t, testkit.ID(1), "laptop", "GET", peers, "", "If-None-Match", header.Get("ETag"), "Prefer", "wait=20")...)
	if took := time.Since(start); status != 304 || took > 5*time.Second {
		t.Errorf("%d after %s", status, took)
	}
	report, _ := json.Marshal(testkit.ReportBody(27812, nil))
	e.Must(t, "", "PUT", "/nodes/api/agent/report", string(report), nil, e.Bound(t, testkit.ID(1), "laptop", "PUT", "/nodes/api/agent/report", string(report))...)
	e.Refused(t, 401, "agent-refused", "", "GET", "/nodes/api/agent/peers", nil, "Nodes-Agent-Token", "junk")
}

// Whatever is wrong with a token, a stranger hears the same, to the letter.
func TestAStrangerLearnsNothingOfATokenInPublic(t *testing.T) {
	admin := testkit.Start(t)
	outside := admin.Public(t, nil)
	admin.Sync(t, "laptop", "nas", "box")
	used := admin.Token(t, "laptop")
	private := admin.URL
	join := func(token, key string) (int, http.Header, string) {
		admin.URL = outside
		defer func() { admin.URL = private }()
		status, header, body := admin.Call(t, "", "POST", "/join", testkit.JoinBody(token, key))
		header.Del("Date")
		return status, header, string(body)
	}
	if status, _, body := join(used, "laptop"); status != 200 {
		t.Fatalf("%d %s", status, body)
	}
	replaced := admin.Token(t, "nas")
	admin.Token(t, "nas")
	expired := admin.Token(t, "box")
	status, header, body := join("qits_node_"+strings.Repeat("x", 43), "a")
	if status != 403 || !strings.Contains(body, "token-refused") {
		t.Fatalf("%d %s", status, body)
	}
	admin.Clock.Add(2 * time.Hour)
	for what, token := range map[string]string{"used": used, "replaced": replaced, "expired": expired, "malformed": "x", "empty": ""} {
		s, h, b := join(token, "another machine")
		if s != status || b != body || h.Get("Nodes-Service-Key") != "" || len(h) != len(header) {
			t.Errorf("%s: %d %s %s", what, s, h, b)
		}
	}
}

// Wrong tokens use up a limit of their own.
func TestStrangersDoNotKeepAMachineFromJoining(t *testing.T) {
	limits := server.NewLimits()
	limits.Joins = rate.NewLimiter(0, 0)
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	token := e.Token(t, "laptop")
	e.URL = e.Public(t, limits)
	e.Refused(t, 429, "rate-limited", "", "POST", "/join", testkit.JoinBody("x", "x"))
	e.Refused(t, 429, "rate-limited", "", "POST", "/join", testkit.JoinBody("qits_node_"+strings.Repeat("x", 43), "x"))
	e.Must(t, "", "POST", "/join", testkit.JoinBody(token, "laptop"), nil)
}

// One client's downloads end, and every other one still gets the agent.
func TestDownloadsOfOneClient(t *testing.T) {
	limits := server.NewLimits()
	limits.PerClient = func() *rate.Limiter { return rate.NewLimiter(0, 5) }
	e := testkit.Start(t)
	private := e.URL
	outside := e.Public(t, limits)
	download := func(url, client string) int {
		r, _ := http.NewRequest("GET", url+"/join/nodes-agent/linux-amd64", nil)
		if client != "" {
			r.Header.Set("Public-Ingress-Client", client)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		if res.StatusCode == 429 && res.Header.Get("Retry-After") == "" {
			t.Error("without Retry-After")
		}
		return res.StatusCode
	}
	count := func(client string) (n int) {
		for range 20 {
			if download(outside, client) == 200 {
				n++
			}
		}
		return n
	}
	if got := []int{count("greedy"), count("b"), count("c")}; !slices.Equal(got, []int{5, 5, 5}) {
		t.Errorf("%d downloads", got)
	}
	if status := download(private, ""); status != 200 {
		t.Errorf("strangers outside lock out the private network: %d", status)
	}
	limits = server.NewLimits()
	limits.PerClient = func() *rate.Limiter { return rate.NewLimiter(0, 2) }
	outside = e.Public(t, limits)
	if got := []int{count(""), count("")}; !slices.Equal(got, []int{2, 0}) {
		t.Errorf("clients without a name: %d downloads", got)
	}
}
