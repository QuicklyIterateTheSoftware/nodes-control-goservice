package server_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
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

// Every route of the service with every method, as an admin: the join, the script and the agent answer, all others are
// not there. The public ingress asks for a download key before the script and the agent.
func TestWhatIsPublic(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	e.Token(t, "laptop")
	_, script := fetch(t, e.URL+"/join/sh")
	scriptSum := sha256.Sum256([]byte(script))
	shaHex := hex.EncodeToString(scriptSum[:])
	e.URL = e.Public(t, nil)
	var spec struct {
		Paths map[string]map[string]any
	}
	if err := yaml.Unmarshal(docs.OpenAPI, &spec); err != nil || len(spec.Paths) < 10 {
		t.Fatalf("%d paths, %v", len(spec.Paths), err)
	}
	paths := []string{"/", "/nodes", "/nodes/", "/nodes/q/health", "/nodes/q/health/ready", "/nodes/q/openapi", "/join/", "/join/x", "/join/sh/",
		"/join/sh/not-a-hash", "/join/sh/" + strings.ToUpper(shaHex), "/join/sh/" + strings.Repeat("0", 64), "/join/sh/" + shaHex,
		"/join/nodes-agent", "/join/nodes-agent/", "/join/nodes-agent/linux-386",
		"/join/nodes-agent/2026.0101.000000/linux-amd64", "/join/nodes-agent/" + testkit.AgentVersion + "/linux-386",
		"/join/nodes-agent/" + testkit.AgentVersion + "/linux-amd64", "/join/nodes-agent/" + testkit.AgentVersion + "/linux-arm64",
		"/nodes/api/agent", "/nodes/api/agent/", "/nodes/api/agent/x",
		"/join/nodes-agent/linux-amd64", "/join/nodes-agent/linux-arm64", "/join/../nodes/api/nodes", "/nodes/api/agent/../nodes", "//join", "/JOIN", "/join/%73h/x", "/join/sh", "/join/probe", "/join/probe/x"}
	for path := range spec.Paths {
		paths = append(paths, strings.NewReplacer("{platform}", "linux-amd64", "{version}", testkit.AgentVersion, "{sha256}", shaHex, "{node}", "laptop", "{caller}", "laptop", "{callee}", "laptop", "{suggestion}", testkit.ID(1)).Replace(path))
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
	want := []string{
		"GET /join/nodes-agent/" + testkit.AgentVersion + "/linux-amd64",
		"GET /join/nodes-agent/" + testkit.AgentVersion + "/linux-arm64",
		"GET /join/nodes-agent/linux-amd64",
		"GET /join/nodes-agent/linux-arm64",
		"GET /join/sh",
		"GET /join/sh/" + shaHex,
		"POST /join",
	}
	if !slices.Equal(open, want) {
		t.Errorf("public are\n%s\nwant\n%s", strings.Join(open, "\n"), strings.Join(want, "\n"))
	}
}

// What the service registers is what the file declares. /join is open on purpose and must say so; the join script and
// the agent below it need the download key of a join token, which this service issues. Until it serves them, they are
// registered and answer 404 (TestWhatIsPublic).
func TestTheDeclaredEndpoints(t *testing.T) {
	raw, err := os.ReadFile("../../.config/qits/endpoints.yml")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Version   int
		Issuer    bool
		Endpoints []struct {
			HTTPS, Access string
			OnDemand      bool `yaml:"on_demand"`
		}
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil || file.Version != 1 || !file.Issuer {
		t.Fatalf("%+v %v", file, err)
	}
	declared := map[string]string{}
	for _, e := range file.Endpoints {
		if !e.OnDemand { // else the rule public-path-down opens a ticket whenever nobody is invited
			t.Errorf("%s is not on demand", e.HTTPS)
		}
		declared[e.HTTPS] = e.Access
	}
	want := map[string]string{server.PublicPrefix: "open", "/join/sh": "key", "/join/nodes-agent": "key", "/join/public-ingress": "key"}
	if !maps.Equal(declared, want) {
		t.Errorf("declared %v, want %v", declared, want)
	}
	if registered := slices.Sorted(slices.Values(server.PublicPrefixes)); !slices.Equal(registered, slices.Sorted(maps.Keys(declared))) {
		t.Errorf("declared %v, registered %q", declared, registered)
	}
}

// The list for a new machine is signed, with the key that its token names, together with the request. A refusal is not.
func TestTheAnswerToAJoinIsSigned(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "nas")
	private := e.URL
	for node, url := range map[string]string{"laptop": private, "nas": e.Public(t, server.NewLimits())} {
		e.URL = private
		token := e.Token(t, node)
		e.URL = url
		text := testkit.ServiceKey(token)
		key, err := base64.RawURLEncoding.DecodeString(text)
		if err != nil || len(key) != ed25519.PublicKeySize {
			t.Fatalf("the token names the key %q", text)
		}
		asked, _ := json.Marshal(testkit.JoinBody(token, node))
		signed := func(asked, answer []byte, header http.Header) bool {
			one, two := sha256.Sum256(asked), sha256.Sum256(answer)
			signature, _ := base64.RawURLEncoding.DecodeString(header.Get("Answer-Signature"))
			return ed25519.Verify(key, slices.Concat([]byte("nodes join\n"), one[:], two[:]), signature)
		}
		status, header, answer := e.Call(t, "", "POST", "/join", string(asked))
		if status != 200 || !signed(asked, answer, header) || signed(append(asked, ' '), answer, header) || signed(asked, append(answer, ' '), header) {
			t.Errorf("%s: %d, signed %q", node, status, header.Get("Answer-Signature"))
		}
		status, header, _ = e.Call(t, "", "POST", "/join", testkit.JoinBody(token, "another"))
		if status != 403 || header.Get("Answer-Signature") != "" {
			t.Errorf("%s, a refusal: %d %s", node, status, header)
		}
		long := `{"token":"` + strings.Repeat("x", 5000) + `"}`
		if status, _, body := e.Call(t, "", "POST", "/join", long); status != 400 || !strings.Contains(string(body), "larger than") {
			t.Errorf("%s, a long body: %d %s", node, status, body)
		}
	}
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
		if s != status || b != body || len(h) != len(header) {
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
