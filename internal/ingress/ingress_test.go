package ingress_test

// The callers through the gate. The service behind it is a stand-in.

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"qits.wohlben.eu/nodes-control-goservice/docs"
	"qits.wohlben.eu/nodes-control-goservice/internal/ingress"
	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

const (
	domain    = "example.test"
	landing   = "https://qits." + domain
	nodesPath = "/nodes/api/nodes"
)

// gated wraps a stand-in service in the full direct-ingress stack against a fake idp.
func gated(t *testing.T) (http.Handler, *testkit.Idp) {
	t.Helper()
	idp := testkit.NewIdp(t)
	t.Setenv("QITS_DOMAIN", domain)
	t.Setenv("QITS_RESOURCE_IDP_URL", idp.URL)
	t.Setenv("QITS_RESOURCE_IDP_CLIENT_ID", "dev-nodes-control")
	t.Setenv("QITS_RESOURCE_IDP_CLIENT_SECRET", "secret")
	tokens, err := auth.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	validator := &auth.Validator{IdpURL: idp.URL}
	service := validator.Middleware("qits:admin")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	mux := http.NewServeMux()
	mux.Handle("/nodes/api/", service)
	open := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	mux.HandleFunc("/nodes/api/names", open)
	mux.HandleFunc("/join", open)
	mux.HandleFunc("/nodes/api/agent/peers", open)
	mux.HandleFunc("/nodes/api/agent/containers/", open)
	mux.HandleFunc("/nodes/api/agent/container-logs/", open)
	mux.HandleFunc("/nodes/api/agent/service-comparisons/", open)
	mux.HandleFunc("/nodes/api/agent/service-logs/", open)
	mux.HandleFunc("/nodes/api/agent/services/", open)
	mux.HandleFunc("/nodes/q/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	session := &auth.SessionGate{Client: tokens} // no paths: Wrap names the session paths
	h := ingress.Wrap(mux, ingress.Options{
		CORS:    true,
		Domain:  domain,
		Gate:    &auth.Normalizer{Validator: validator, Client: tokens},
		Session: session,
	})
	if !slices.Equal(session.Paths, ingress.SessionPaths) {
		t.Fatalf("the session gate guards %v, want %v", session.Paths, ingress.SessionPaths)
	}
	return h, idp
}

func serve(h http.Handler, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTheLandingPageReadsTheNodesWithAPersonsToken(t *testing.T) {
	h, idp := gated(t)
	preflight := serve(h, http.MethodOptions, nodesPath, map[string]string{
		"Origin":                         landing,
		"Access-Control-Request-Method":  "GET",
		"Access-Control-Request-Headers": "authorization",
	})
	if preflight.Code != http.StatusNoContent || preflight.Header().Get("Access-Control-Allow-Origin") != landing {
		t.Fatalf("preflight = %d %v", preflight.Code, preflight.Header())
	}
	read := serve(h, http.MethodGet, nodesPath, map[string]string{
		"Origin":        landing,
		"Authorization": "Bearer " + idp.Mint(t, "a-person", "qits:admin"),
	})
	if read.Code != http.StatusOK || read.Header().Get("Access-Control-Allow-Origin") != landing ||
		read.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("read = %d %v", read.Code, read.Header())
	}
}

func TestWhatIsAnonymous(t *testing.T) {
	h, _ := gated(t)
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/nodes/q/health/ready", http.StatusOK},
		{"/nodes/q/health/live", http.StatusOK},
		{"/nodes/api/names", http.StatusOK},
		{"/join", http.StatusOK},
		{nodesPath, http.StatusUnauthorized},
		{"/nodes/api/names/", http.StatusUnauthorized},
		{"/nodes/api/agent/peers", http.StatusOK},
		{"/nodes/api/agent/containers/x/inspect", http.StatusOK},
		{"/nodes/api/agent/container-logs/x", http.StatusOK},
		{"/nodes/api/agent/service-comparisons/x", http.StatusOK},
		{"/nodes/api/agent/service-logs/x", http.StatusOK},
		{"/nodes/api/agent/services/x/inspect", http.StatusOK},
		{"/nodes/api/agent/containersx", http.StatusUnauthorized},
		{"/nodes/api/services", http.StatusUnauthorized},
		{"/nodes/api/containers", http.StatusUnauthorized},
		{"/nodes/api/orphans", http.StatusUnauthorized},
		{"/nodes/api/agent", http.StatusUnauthorized},
		{"/nodes/api/agent/", http.StatusUnauthorized},
		{"/nodes/q/openapi", http.StatusUnauthorized},
	} {
		if rec := serve(h, http.MethodGet, tc.path, nil); rec.Code != tc.want {
			t.Errorf("GET %s = %d, want %d", tc.path, rec.Code, tc.want)
		}
	}
}

// What the document marks as open, and nothing else, passes without a credential.
func TestTheOpenPathsAreThoseOfTheDocument(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]struct {
			Open string `yaml:"x-qits-open"`
		}
	}
	if err := yaml.Unmarshal(docs.OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	var want, got []string
	below := map[string]bool{} // the prefixes that have an operation
	for path, operations := range spec.Paths {
		paths := []string{path}
		if before, ok := strings.CutSuffix(path, "{platform}"); ok {
			paths = nil
			for _, platform := range programs.Platforms {
				paths = append(paths, before+platform)
			}
		}
		if i := slices.IndexFunc(ingress.OpenPrefixes, func(p string) bool { return path == p || strings.HasPrefix(path, p+"/") }); i >= 0 {
			below[ingress.OpenPrefixes[i]] = true
			for method, operation := range operations {
				if operation.Open == "" {
					t.Errorf("%s %s is below an open prefix, and not marked", method, path)
				}
			}
			continue
		}
		for _, operation := range operations {
			if operation.Open != "" && !slices.Contains(want, paths[0]) {
				want = append(want, paths...)
			}
		}
	}
	for _, path := range ingress.OpenPaths {
		if !strings.HasPrefix(path, "/nodes/q/health") { // the probes are no operations
			got = append(got, path)
		}
	}
	if len(below) != len(ingress.OpenPrefixes) {
		t.Errorf("not every prefix of %q has an operation: %v", ingress.OpenPrefixes, below)
	}
	slices.Sort(want)
	slices.Sort(got)
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("open are  %q\nmarked are %q", got, want)
	}
}

func TestASignedInBrowserIsStillRefusedTheApiWithItsCookieAlone(t *testing.T) {
	h, _ := gated(t)
	rec := serve(h, http.MethodGet, nodesPath, map[string]string{"Cookie": "qits-session=session-0001"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("a cookie on the API = %d, want 401", rec.Code)
	}
}

func TestWithNoOptionsNothingIsInFront(t *testing.T) {
	h := ingress.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }), ingress.Options{})
	if rec := serve(h, http.MethodGet, nodesPath, nil); rec.Code != http.StatusTeapot {
		t.Fatalf("got %d", rec.Code)
	}
}
