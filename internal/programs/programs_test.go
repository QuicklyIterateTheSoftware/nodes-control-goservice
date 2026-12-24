package programs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
)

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
