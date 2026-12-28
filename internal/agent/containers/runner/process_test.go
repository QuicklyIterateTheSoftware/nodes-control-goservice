package runner

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// controlService answers the calls of the process. Its first list is empty; the second one has a container with a secret,
// sealed for the key in the first report.
type controlService struct {
	mu     sync.Mutex
	list   control.WantedList
	last   control.ContainersReport
	bodies strings.Builder
}

func (s *controlService) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bodies.Write(body)
	status, out := http.StatusNoContent, []byte{}
	switch {
	case r.Method == http.MethodGet:
		status = http.StatusOK
		out, _ = json.Marshal(s.list)
	case strings.HasSuffix(r.URL.Path, "/agent/containers"):
		status, out = http.StatusOK, []byte(`{"inspect":["`+one+`"]}`)
		var last control.ContainersReport
		_ = json.Unmarshal(body, &last)
		s.last = last
		if len(s.list.Containers) == 0 {
			key, _ := base64.StdEncoding.DecodeString(s.last.SealingKey)
			raw, _ := box.SealAnonymous(nil, []byte(`{"secrets":{"TOKEN":"hush-hush"},"registryLogin":{"username":"u","password":"pass-word"}}`), (*[32]byte)(key), rand.Reader)
			sealed := base64.StdEncoding.EncodeToString(raw)
			c := wanted(one, 1)
			c.SecretNames, c.Sealed, c.SealedFor, c.Spec.Image = []string{"TOKEN"}, &sealed, &s.last.SealingKey, "private:1"
			s.list.Containers, s.list.Revision = []control.WantedContainer{c}, 2
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Etag": {`"` + string(rune('0'+s.list.Revision)) + `"`}}, Body: io.NopCloser(strings.NewReader(string(out))), Request: r}, nil
}

// The loop in its process: from the sealed request to the container, and back to the report and the inspect document.
func TestInTheProcess(t *testing.T) {
	top := t.TempDir()
	d := enginetest.New(t)
	d.Publish("private:1", enginetest.Image{Login: &enginetest.Login{Username: "u", Password: "pass-word"}})
	service := &controlService{list: control.WantedList{Version: 1, Revision: 1, Network: control.ContainerNetwork{ID: node, Name: "nodes-containers"},
		Containers: []control.WantedContainer{}, Removals: []control.Removal{}, Logs: []control.LogQuestion{}}}
	state, err := os.ReadFile("../../testdata/oldest-state.json")
	if err != nil {
		t.Fatal(err)
	}
	file := agent.File(filepath.Join(top, "agent"))
	_ = os.MkdirAll(filepath.Dir(file), 0o700)
	_ = os.WriteFile(file, state, 0o600)
	var log syncBuffer
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() {
		ended <- containers.Run(ctx, containers.Options{StateDir: filepath.Join(top, "own"), RuntimeDir: filepath.Join(top, "run"), AgentStateDir: filepath.Join(top, "agent"),
			AgentRuntimeDir: filepath.Join(top, "agent-run"), ControlFile: agent.ControlFile(filepath.Join(top, "etc")), Version: "dev", Log: slog.New(slog.NewTextHandler(&log, nil)), HTTP: &http.Client{Transport: service},
			Loop: New(Options{Docker: engine.New(d.Socket), DaemonStart: d.StartedAt, Tick: 5 * time.Millisecond})})
	}()
	defer func() {
		cancel()
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		service.mu.Lock()
		r, bodies := service.last, service.bodies.String()
		service.mu.Unlock()
		if len(r.Containers) == 1 && r.Containers[0].State == control.StateRunning && r.Revision == 2 && strings.Contains(bodies, "TOKEN=***") {
			if strings.Contains(bodies, "hush-hush") || strings.Contains(bodies, "pass-word") {
				t.Error("a secret has left the machine")
			}
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%s\n%s", show(r), log.String())
		}
	}
	c, _ := d.Container(named(one))
	if len(c.Config.Env) != 1 || c.Config.Env[0] != "TOKEN=hush-hush" {
		t.Errorf("%q", c.Config.Env)
	}
	files, _ := filepath.Glob(filepath.Join(top, "own", "*"))
	for _, f := range files {
		if raw, _ := os.ReadFile(f); strings.Contains(string(raw), "hush-hush") || strings.Contains(string(raw), "pass-word") {
			t.Errorf("a secret is in %s", f)
		}
	}
	if strings.Contains(log.String(), "hush-hush") || strings.Contains(log.String(), "pass-word") {
		t.Error("a secret is in the log")
	}
}
