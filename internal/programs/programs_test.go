package programs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
)

// releases is a store with several releases, the newest first. A program is its version and its build.
type releases struct {
	mu        sync.Mutex
	list      []release
	downloads map[string]int
	down      bool
}

type release struct {
	version, build string
	// broken is a platform whose program is not what the list says, and missing one that is not there yet.
	broken, missing string
}

func (s *releases) set(list ...release) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list, s.downloads = list, map[string]int{}
}

func (r release) content(platform string) string {
	return platform + " " + r.version + " nodes-agent-build:" + r.build
}

func (s *releases) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	for _, platform := range programs.Platforms {
		name := "nodes-agent-" + platform
		if r.URL.Path == "/api/repositories/daemons/daemons/"+name+"/versions" {
			list := []any{}
			for _, one := range s.list {
				if one.missing != platform {
					sum := sha256.Sum256([]byte(one.content(platform)))
					list = append(list, map[string]any{"version": one.version, "digest": "sha256:" + hex.EncodeToString(sum[:])})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"versions": list})
			return
		}
		for _, one := range s.list {
			if r.URL.Path == "/daemons/"+name+"/"+one.version {
				s.downloads[one.version+" "+platform]++
				content := one.content(platform)
				if one.broken == platform {
					content += " broken"
				}
				_, _ = io.WriteString(w, content)
				return
			}
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

var (
	own   = strings.Repeat("a", 64)
	other = strings.Repeat("b", 64)
	third = strings.Repeat("c", 64)
)

func serving(t *testing.T, build string) (*releases, *programs.Programs, *bytes.Buffer) {
	t.Helper()
	s := &releases{}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	log := &bytes.Buffer{}
	return s, &programs.Programs{Own: build, Base: srv.URL, HTTP: srv.Client(), Log: slog.New(slog.NewTextHandler(log, nil))}, log
}

func offers(t *testing.T, p *programs.Programs, version string) {
	t.Helper()
	for _, platform := range programs.Platforms {
		got, ok := p.Get(platform)
		if ok != (version != "") || got.Version != version || ok && (got.Build != own || !strings.HasPrefix(string(got.Content), platform)) {
			t.Errorf("%s: %q %s, want %q", platform, got.Version, got.Build, version)
		}
	}
}

func TestOnlyTheOwnBuildIsTaken(t *testing.T) {
	s, p, _ := serving(t, own)
	refresh := func(want string) {
		t.Helper()
		err := p.Refresh(t.Context())
		if got := fmt.Sprint(err); want == "" && err != nil || want != "" && !strings.Contains(got, want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
	offers(t, p, "")

	// Behind later releases with another agent, each of which is read once, and for one platform.
	list := []release{{version: "5", build: third}, {version: "4", build: other}, {version: "3", build: own}, {version: "2", build: other}}
	s.set(list...)
	for range 3 {
		refresh("")
		offers(t, p, "3")
	}
	if want := map[string]int{"5 linux-amd64": 1, "4 linux-amd64": 1, "3 linux-amd64": 1, "3 linux-arm64": 1}; !maps.Equal(s.downloads, want) {
		t.Errorf("downloads %v, want %v", s.downloads, want)
	}

	// A later release with the same agent is taken, once both of its programs are there and right.
	s.set(append([]release{{version: "6", build: own, missing: "linux-arm64"}}, list...)...)
	refresh("")
	offers(t, p, "3")
	for _, platform := range programs.Platforms {
		s.set(append([]release{{version: "6", build: own, broken: platform}}, list...)...)
		refresh("not what its digest says")
		offers(t, p, "3")
	}
	s.set(append([]release{{version: "6", build: own}}, list...)...)
	refresh("")
	offers(t, p, "6")

	// What it has stays when the store has it no more, or is down.
	s.set(release{version: "8", build: other}, release{version: "7", build: third})
	refresh("not after a restart")
	offers(t, p, "6")
	s.down = true
	refresh("503")
	offers(t, p, "6")
}

func TestAStoreWithoutTheOwnBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &releases{}
		s.set(release{version: "2", build: other}, release{version: "1", build: third})
		log := &bytes.Buffer{}
		p := &programs.Programs{Own: own, Base: "http://store", HTTP: &http.Client{Transport: direct{s}}, Log: slog.New(slog.NewTextHandler(log, nil))}
		go p.Keep(t.Context(), 5*time.Minute)
		time.Sleep(time.Hour)
		synctest.Wait()
		offers(t, p, "")
		if out := log.String(); strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, own) {
			t.Errorf("one WARN with the build is wanted: %s", out)
		}
		s.set(release{version: "3", build: own}, release{version: "2", build: other})
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		offers(t, p, "3")
		if out := log.String(); strings.Count(out, "level=WARN") != 1 {
			t.Errorf("%s", out)
		}
	})
}

// direct answers without a network, whose connections synctest does not know.
type direct struct{ http.Handler }

func (d direct) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	d.ServeHTTP(w, r)
	return w.Result(), nil
}

func TestTheBuildInAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "agent-build")
	if got, err := programs.BuildIn(file); got != "" || err != nil {
		t.Errorf("without a file: %q %v", got, err)
	}
	for content, want := range map[string]string{own + "\n": own, "": "", "\n": "", own[1:]: "", own + "a": "", "nodes-agent-build:" + own: ""} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := programs.BuildIn(file); got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q %v", content, got, err)
		}
	}
}

// store is qits-artifacts: its answers are held to its own recordings by the pact in internal/contracts.
type store struct {
	version   string
	content   []byte
	digest    string
	status    int
	downloads int
}

func (s *store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case s.status != 0:
		w.WriteHeader(s.status)
	case strings.HasSuffix(r.URL.Path, "/versions"):
		_ = json.NewEncoder(w).Encode(map[string]any{"versions": []any{
			map[string]any{"version": s.version, "digest": s.digest}, map[string]any{"version": "1", "digest": "sha256:" + strings.Repeat("0", 64)},
		}})
	case r.URL.Path == "/artifacts/daemons/nodes-agent-linux-amd64/"+s.version || r.URL.Path == "/artifacts/daemons/nodes-agent-linux-arm64/"+s.version:
		s.downloads++
		_, _ = w.Write(s.content)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *store) release(version, content string) {
	sum := sha256.Sum256([]byte(content))
	s.version, s.content, s.digest = version, []byte(content), "sha256:"+hex.EncodeToString(sum[:])
}

// Without a build of its own, as in a service that was built by hand.
func TestTheNewestReleaseIsKept(t *testing.T) {
	s := &store{}
	srv := httptest.NewServer(s)
	defer srv.Close()
	var log bytes.Buffer
	p := &programs.Programs{Base: srv.URL + "/artifacts", HTTP: srv.Client(), Log: slog.New(slog.NewTextHandler(io.MultiWriter(&log), nil))}
	refresh := func() error { return p.Refresh(context.Background()) }
	has := func(version string) {
		t.Helper()
		for _, platform := range programs.Platforms {
			if got, ok := p.Get(platform); !ok || got.Version != version || got.SHA256 != s.digest[7:] && version == s.version {
				t.Errorf("%s: %s %s", platform, got.Version, got.SHA256)
			}
		}
	}

	s.status = 503
	if err := refresh(); err == nil {
		t.Error("a store that is down is well")
	}
	if _, ok := p.Get("linux-amd64"); ok {
		t.Error("a program from nowhere")
	}

	s.status = 0
	s.release("2026.1.0", "one")
	if err := refresh(); err != nil {
		t.Fatal(err)
	}
	has("2026.1.0")
	if err := refresh(); err != nil || s.downloads != 2 {
		t.Errorf("read again without need: %d downloads, %v", s.downloads, err)
	}

	// What is not what its digest says never replaces what is there, nor does a version that is shell.
	s.release("2026.2.0", "two")
	s.content = []byte("another")
	if err := refresh(); err == nil {
		t.Error("a wrong content is taken")
	}
	has("2026.1.0")
	s.release("2026.2.0'; reboot; '", "two")
	if err := refresh(); err == nil {
		t.Error("a version that is shell is taken")
	}
	has("2026.1.0")

	s.release("2026.2.0", "two")
	if err := refresh(); err != nil {
		t.Fatal(err)
	}
	has("2026.2.0")
}

func TestValidVersion(t *testing.T) {
	for _, v := range []string{"2026.1224.93000", "1", "0.1.0-rc1+build.2", "a_b"} {
		if !programs.ValidVersion(v) {
			t.Errorf("%q should be valid", v)
		}
	}
	for _, v := range []string{"", ".", "-1", "../x", "2026.1/x", "2026.1;reboot", strings.Repeat("a", 129)} {
		if programs.ValidVersion(v) {
			t.Errorf("%q should be invalid", v)
		}
	}
}

func TestOpenStreamsAVersion(t *testing.T) {
	s, p, _ := serving(t, own)
	s.set(release{version: "2026.2.0", build: other}, release{version: "2026.1.0", build: own})

	body, length, err := p.Open(t.Context(), "nodes-agent-linux-amd64", "2026.1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	want := release{version: "2026.1.0", build: own}.content("linux-amd64")
	if string(got) != want || length != int64(len(want)) {
		t.Errorf("got %q (len %d), want %q (len %d)", got, length, want, len(want))
	}

	if _, _, err := p.Open(t.Context(), "nodes-agent-linux-amd64", "2026.9.9"); err != programs.ErrNotFound {
		t.Errorf("missing version: got %v, want ErrNotFound", err)
	}

	s.down = true
	if _, _, err := p.Open(t.Context(), "nodes-agent-linux-amd64", "2026.1.0"); err == nil || err == programs.ErrNotFound {
		t.Errorf("down store: got %v, want non-NotFound error", err)
	}
}
