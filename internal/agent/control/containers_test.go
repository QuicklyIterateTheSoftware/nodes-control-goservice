package control_test

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const wantedList = `{ "version": 1, "revision": 17,
  "network": { "id": "0198c0de-0000-7000-8000-000000000001", "name": "nodes-containers" },
  "containers": [ { "id": "11111111-0000-4000-8000-000000000001", "generation": 3, "wanted": "running", "consumer": "qits-workspaces", "memoryMb": 4096,
    "spec": { "image": "registry.example.org/a/b:1@sha256:00", "entrypoint": ["sh", "-c"], "command": ["sleep 1"], "workingDirectory": "/workspace", "user": "1000", "groups": ["27"],
      "environment": {"A": "b", "EMPTY": ""}, "network": null, "devices": ["/dev/kvm"], "restart": {"policy": "on-failure", "maximumRetries": 3}, "init": true,
      "sharedMemoryMb": 64, "stopTimeoutSeconds": 0, "dropCapabilities": true, "noNewPrivileges": false, "imageBuilds": true, "processSandbox": true, "swapMb": 2048, "tmpfs": [ {"path": "/go-tmp", "sizeMb": 1024} ],
      "volumes": [ {"id": "22222222-0000-4000-8000-000000000001", "name": "work", "dockerName": "nodes-11111111-0000-4000-8000-000000000001-work", "path": "/workspace", "readOnly": false, "subpath": null} ],
      "sharedVolumes": [ {"id": "22222222-0000-4000-8000-000000000002", "name": "qits_m2", "path": "/m2", "readOnly": true, "subpath": "a/b"} ],
      "directories": [ {"source": "/srv/qits", "path": "/all", "readOnly": true, "create": false}, {"source": "/srv/qits/workspaces/17", "path": "/w", "readOnly": false, "create": true} ] },
    "secretNames": ["TOKEN"], "sealed": "c2VhbGVk", "sealedFor": "bm9kZS1rZXktb2YtYm94LTAwMDAwMDAwMDAwMDAwMDA=" },
   { "id": "11111111-0000-4000-8000-000000000002", "generation": 1, "wanted": "ended", "later": true } ],
  "removals": [ { "kind": "volume", "id": "33333333-0000-4000-8000-000000000001" } ],
  "logs": [ { "id": "question-1", "container": "11111111-0000-4000-8000-000000000001", "cursor": null, "limit": 500 } ] }`

func TestTheWantedList(t *testing.T) {
	node := testkit.ID(1)
	l, err := control.ParseWanted([]byte(wantedList), node)
	if err != nil {
		t.Fatal(err)
	}
	c := l.Containers[0]
	if l.Revision != 17 || l.Network.Name != "nodes-containers" || c.Spec.Restart.MaximumRetries != 3 || *c.Spec.StopTimeoutSeconds != 0 || c.Spec.Environment["A"] != "b" ||
		c.Spec.Network != "" || !c.Spec.ImageBuilds || c.Spec.Volumes[0].Subpath != nil || *c.Spec.SharedVolumes[0].Subpath != "a/b" || c.Spec.SharedVolumes[0].DockerName != "qits_m2" ||
		*c.Sealed != "c2VhbGVk" || l.Removals[0].Kind != control.RemoveVolume || l.Logs[0].Limit != 500 || *l.Containers[1].Spec.StopTimeoutSeconds != 10 {
		t.Errorf("%+v", l)
	}
	if d := c.Spec.Directories; !slices.Equal(d, []control.Directory{{Source: "/srv/qits", Path: "/all", ReadOnly: true}, {Source: "/srv/qits/workspaces/17", Path: "/w", Create: true}}) {
		t.Errorf("%+v", d)
	}
	if s := c.Spec; !s.ProcessSandbox || s.SwapMb != 2048 || !slices.Equal(s.Tmpfs, []control.Tmpfs{{Path: "/go-tmp", SizeMb: 1024}}) {
		t.Errorf("%+v", s)
	}
	if again, err := json.Marshal(l); err != nil {
		t.Error(err)
	} else if two, err := control.ParseWanted(again, node); err != nil || !reflect.DeepEqual(l, two) {
		t.Errorf("written and read again: %+v, %v", two, err)
	}

	change := func(old, new string) string {
		if !strings.Contains(wantedList, old) {
			t.Fatalf("no %s in the list", old)
		}
		return strings.Replace(wantedList, old, new, 1)
	}
	// A control service from before does not have the field.
	for _, doc := range []string{change(`"directories": [`, `"others": [`), change(`"directories": [`, `"directories": null, "others": [`)} {
		if l, err := control.ParseWanted([]byte(doc), node); err != nil || len(l.Containers[0].Spec.Directories) != 0 {
			t.Errorf("without directories: %+v, %v", l, err)
		}
	}
	for _, source := range []string{"", "/", "/srv", "/srv/", "/srv/../etc", "/srv/qits/../../etc", "/etc", "/srvx/a", "srv/qits", "/srv/qits/", "/srv//qits", "/srv/./qits", "//srv/qits", `/srv/a\u0000b`, "/srv/" + strings.Repeat("a", 4096)} {
		if _, err := control.ParseWanted([]byte(change(`"/srv/qits/workspaces/17"`, `"`+source+`"`)), node); err == nil || !strings.Contains(err.Error(), "directory") {
			t.Errorf("the directory %.80q: %v", source, err)
		}
	}
	for name, doc := range map[string]string{
		"a tmpfs at no path": change(`"/go-tmp"`, `"go-tmp"`), "a tmpfs without a size": change(`"sizeMb": 1024`, `"sizeMb": 0`), "swap below nothing": change(`"swapMb": 2048`, `"swapMb": -1`),
		"a sandbox alone":        change(`"imageBuilds": true`, `"imageBuilds": false`),
		"a directory at no path": change(`"/w"`, `"w"`), "too many directories": change(`"directories": [`, `"directories": [`+strings.Repeat(`{"source": "/srv/a", "path": "/a"},`, 1000)),
		"another version": change(`"version": 1`, `"version": 2`), "no revision": change(`"revision": 17,`, ""), "a negative revision": change(`17`, `-17`),
		"no removals": change(`"removals"`, `"others"`), "no containers": change(`"containers"`, `"others"`), "no logs": change(`"logs"`, `"others"`), "no network": change(`"network": {`, `"other": {`),
		"another node's": change(node, testkit.ID(2)), "too large": wantedList + strings.Repeat(" ", 16<<20), "no JSON": wantedList[:300],
		"the machine's network": change(`"nodes-containers"`, `"host"`),
		"an id that is none":    change("11111111-0000-4000-8000-000000000001", "../x"), "an id twice": change("11111111-0000-4000-8000-000000000002", "11111111-0000-4000-8000-000000000001"),
		"no generation": change(`"generation": 3,`, ""), "a wish that is unknown": change(`"running"`, `"paused"`), "no memory": change(`4096`, `0`), "no consumer": change("qits-workspaces", ""),
		"no image": change("registry.example.org/a/b:1@sha256:00", ""), "a user with a NUL": change(`"1000"`, `"\u0000"`), "a path that is none": change(`"/m2"`, `"m2"`),
		"the host's network": change(`"network": null`, `"network": "host"`), "another container's network": change(`"network": null`, `"network": "container:x"`),
		"a disk": change("/dev/kvm", "/dev/sda"), "another restart policy": change("on-failure", "sometimes"), "a long stop": change(`"stopTimeoutSeconds": 0`, `"stopTimeoutSeconds": 301`),
		"a build as root": change(`"1000"`, `"0"`), "a build with capabilities": change(`"dropCapabilities": true`, `"dropCapabilities": false`),
		"a directory as a volume": change(`"qits_m2"`, `"/etc"`), "a container's volume as a shared one": change(`"qits_m2"`, `"nodes-x"`), "a strange volume": change(`"nodes-11111111`, `"x-11111111`),
		"a subpath outside": change(`"a/b"`, `"a/../../b"`), "an absolute subpath": change(`"a/b"`, `"/a"`),
		"secrets for nobody": change(`"sealedFor": "bm9kZS1rZXktb2YtYm94LTAwMDAwMDAwMDAwMDAwMDA="`, `"sealedFor": null`), "secrets for no key": change("bm9kZS1rZXktb2YtYm94LTAwMDAwMDAwMDAwMDAwMDA=", "AAAA"),
		"secrets that are none": change("c2VhbGVk", "%"), "a secret with a comma": change(`"TOKEN"`, `"A,B"`), "a variable that is none": change(`"A": "b"`, `"A=B": "b"`),
		"a removal of something else": change(`"volume"`, `"network"`), "a removal without an id": change("33333333-0000-4000-8000-000000000001", ""), "a question for too much": change("500", "1001"),
	} {
		if l, err := control.ParseWanted([]byte(doc), node); err == nil {
			t.Errorf("%s was taken: %+v", name, l)
		} else if strings.Contains(err.Error(), "c2VhbGVk") {
			t.Errorf("%s: the error shows the secrets", name)
		}
	}
}

func TestTheCallsAboutContainers(t *testing.T) {
	var got struct {
		method, path, etag, prefer, hash, body string
	}
	answer := func(w http.ResponseWriter) {}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := jwt.MapClaims{}
		if _, err := jwt.ParseWithClaims(r.Header.Get("Nodes-Agent-Token"), claims, func(*jwt.Token) (any, error) { return signer("laptop").Public(), nil },
			jwt.WithoutClaimsValidation()); err != nil || claims["sub"] != testkit.ID(1) {
			t.Errorf("%s %s: %v", r.Method, r.URL, err)
		}
		raw, _ := io.ReadAll(r.Body)
		got.method, got.path, got.etag, got.prefer, got.hash, got.body = r.Method, r.URL.Path, r.Header.Get("If-None-Match"), r.Header.Get("Prefer"), r.Header.Get(control.InspectHash), string(raw)
		answer(w)
	}))
	defer srv.Close()
	c := &control.Client{Base: srv.URL, HTTP: http.DefaultClient, Now: time.Now, ID: testkit.ID(1), Key: signer("laptop")}
	ctx := t.Context()

	answer = func(w http.ResponseWriter) { w.Header().Set("ETag", `"1"`); _, _ = io.WriteString(w, wantedList) }
	if raw, etag, err := c.Containers(ctx, "", time.Minute); err != nil || etag != `"1"` || string(raw) != wantedList || got.prefer != "" || got.path != "/nodes/api/agent/containers" {
		t.Errorf("%s %v %+v", etag, err, got)
	}
	answer = func(w http.ResponseWriter) { w.WriteHeader(304) }
	if raw, etag, err := c.Containers(ctx, `"1"`, 50*time.Second); err != nil || etag != `"1"` || raw != nil || got.etag != `"1"` || got.prefer != "wait=50" {
		t.Errorf("%s %v %+v", etag, err, got)
	}
	answer = func(w http.ResponseWriter) { w.Header().Set("ETag", `"2"`); w.WriteHeader(304) }
	if _, _, err := c.Containers(ctx, `"1"`, 0); err == nil {
		t.Error("the answer to another question was taken")
	}
	// More than a peer list may have, and more than any list may have.
	for size, good := range map[int]bool{2 << 20: true, 15 << 20: true, 17 << 20: false} {
		answer = func(w http.ResponseWriter) { _, _ = io.WriteString(w, wantedList+strings.Repeat(" ", size)) }
		raw, _, err := c.Containers(ctx, "", 0)
		if err != nil {
			t.Error(err)
		}
		if _, err := control.ParseWanted(raw, testkit.ID(1)); (err == nil) != good {
			t.Errorf("%d bytes: %v", size, err)
		}
	}

	answer = func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"inspect": ["11111111-0000-4000-8000-000000000001", "../x"], "later": 1}`)
	}
	if ids, err := c.PutContainers(ctx, control.ContainersReport{SealingKey: "k", Containers: []control.ReportedContainer{{ID: "a", State: control.StateRunning}}}); err != nil || len(ids) != 1 {
		t.Errorf("%q %v", ids, err)
	}
	// Every field is there, null where nothing is known.
	want := `{"agentVersion":"dev","sealingKey":"k","revision":0,"docker":null,"containers":[{"id":"a","generation":0,"consumer":"","state":"running","health":"","startedAt":null,` +
		`"finishedAt":null,"exitCode":null,"outOfMemory":false,"image":"","imageDigest":null,"memoryUsedBytes":null,"problem":null,"pull":null,"inspectHash":null,"limitMb":null,"limitChange":null}],"volumes":[],"memory":null,"volumeNames":[],"containerNetworks":[],"taskContainers":[],"swarm":null,"directories":false}`
	if got.body != want || got.method != "PUT" {
		t.Errorf("%+v", got)
	}
	for _, bad := range []string{``, `[]`} {
		answer = func(w http.ResponseWriter) { _, _ = io.WriteString(w, bad) }
		if ids, err := c.PutContainers(ctx, control.ContainersReport{}); err == nil {
			t.Errorf("%q gives %q", bad, ids)
		}
	}

	answer = func(w http.ResponseWriter) { w.WriteHeader(204) }
	if err := c.PutInspect(ctx, "a", "hash", []byte(`{"x":1}`)); err != nil || got.path != "/nodes/api/agent/containers/a/inspect" || got.hash != "hash" || got.body != `{"x":1}` {
		t.Errorf("%v %+v", err, got)
	}
	if err := c.PutInspect(ctx, "a", "hash", make([]byte, control.MaxInspect+1)); !errors.Is(err, control.ErrTooLarge) {
		t.Error(err)
	}
	next := "x"
	at := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	if err := c.PutLogs(ctx, "q", control.LogAnswer{Lines: []control.LogLine{{At: at, Stream: "stdout", Text: "a"}}, NextCursor: &next}); err != nil ||
		got.path != "/nodes/api/agent/container-logs/q" || got.body != `{"lines":[{"at":"2026-01-02T03:04:05.000000006Z","stream":"stdout","text":"a"}],"nextCursor":"x","problem":null}` {
		t.Errorf("%v %+v", err, got)
	}
	if err := c.PutComparison(ctx, "q", control.ServiceComparison{Found: true, Changes: []control.ServiceChange{{Field: "image", Change: "changed"}}}); err != nil ||
		got.path != "/nodes/api/agent/service-comparisons/q" ||
		got.body != `{"found":true,"changes":[{"field":"image","name":null,"change":"changed","replacesTasks":false}],"replacesTasks":false,"problems":[],"problem":null}` {
		t.Errorf("%v %+v", err, got)
	}
	if err := c.PutComparison(ctx, "q", control.ServiceComparison{Problems: []string{strings.Repeat("x", control.MaxComparison)}}); !errors.Is(err, control.ErrTooLarge) {
		t.Error(err)
	}
	if err := c.PutLogs(ctx, "q", control.LogAnswer{Lines: []control.LogLine{{Text: strings.Repeat("x", control.MaxLogAnswer)}}}); !errors.Is(err, control.ErrTooLarge) {
		t.Error(err)
	}
	answer = func(w http.ResponseWriter) {
		w.WriteHeader(404)
		_, _ = io.WriteString(w, `{"code":"unknown-question","message":"x"}`)
	}
	if err := c.PutLogs(ctx, "q", control.LogAnswer{}); !control.Is(err, 404, "unknown-question") || !strings.HasPrefix(got.body, `{"lines":[]`) {
		t.Errorf("%v %+v", err, got)
	}
}

// The service itself: a container that is requested there arrives here as it was asked for, and is gone after its end.
func TestTheContainersOfTheService(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	e.Join(t, "laptop", "laptop")
	c := client(e, testkit.ID(1), "laptop")
	ctx := t.Context()
	report := control.ContainersReport{AgentVersion: "dev", SealingKey: testkit.Key("sealing"), Docker: &control.Docker{Version: "29.1", Swarm: "none", KVM: true, Architecture: "amd64"}, Directories: true, Abilities: control.ContainerAbilities()}
	if ids, err := c.PutContainers(ctx, report); err != nil || len(ids) != 0 {
		t.Fatalf("%q %v", ids, err)
	}
	busy := 1.0
	if err := c.Resources(ctx, control.Resources{Memory: control.Memory{TotalBytes: 8 << 30, AvailableBytes: 8 << 30}, CPU: control.CPU{Cores: 1, BusyPercent: &busy}}); err != nil {
		t.Fatal(err)
	}
	const id = "11111111-0000-4000-8000-000000000001"
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/containers/"+id, map[string]any{
		"consumer": "test", "project": "qits", "component": "test", "memoryMb": 64, "image": "registry.example.org/a:1", "environment": map[string]string{"A": "b"}, "secrets": map[string]string{"TOKEN": "hush"},
		"devices": []string{"/dev/kvm"}, "directories": []any{map[string]any{"name": "work", "path": "/work"}},
	}, nil)
	raw, etag, err := c.Containers(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	l, err := control.ParseWanted(raw, testkit.ID(1))
	if err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	w := l.Containers[0]
	if w.ID != id || w.Wanted != control.WantedRunning || w.Sealed == nil || *w.SealedFor != report.SealingKey || w.SecretNames[0] != "TOKEN" ||
		!slices.Equal(w.Spec.Directories, []control.Directory{{Source: "/srv/qits/test/work", Path: "/work", Create: true, Managed: true}}) || w.Spec.Environment["A"] != "b" || strings.Contains(string(raw), "hush") {
		t.Errorf("%s", raw)
	}
	if raw, same, err := c.Containers(ctx, etag, time.Second); raw != nil || same != etag || err != nil {
		t.Errorf("without a change: %s, %v", raw, err)
	}

	document := []byte(`{"Id":"x"}`)
	hash := fmt.Sprintf("%x", sha256.Sum256(document))
	report.Revision = l.Revision
	report.Containers = []control.ReportedContainer{{ID: id, Generation: 1, Consumer: "test", State: control.StateRunning, Health: "none", Image: "a", InspectHash: &hash}}
	if ids, err := c.PutContainers(ctx, report); err != nil || len(ids) != 1 {
		t.Fatalf("%q %v", ids, err)
	}
	if err := c.PutInspect(ctx, id, hash, document); err != nil {
		t.Error(err)
	}
	if ids, err := c.PutContainers(ctx, report); err != nil || len(ids) != 0 {
		t.Errorf("after the document: %q %v", ids, err)
	}
	if err := c.PutLogs(ctx, testkit.ID(9), control.LogAnswer{}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("logs that nobody waits for: %v", err)
	}
}
