package server_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func tmpfs(path string, sizeMb int) map[string]any {
	return map[string]any{"path": path, "sizeMb": sizeMb}
}

// says requests a container, which has to be refused, and gives the message.
func says(t *testing.T, e *testkit.Env, status int, code, method, path string, body any) string {
	t.Helper()
	e.Refused(t, status, code, testkit.Admin, method, path, body)
	_, _, raw := e.Call(t, testkit.Admin, method, path, body)
	var p struct{ Message string }
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p.Message
}

func TestTmpfsSwapAndSandboxInTheWantedList(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 1000)
	alpha.abilities = []string{"swap", "tmpfs", "process-sandbox", "a later one"}
	alpha.report(t)
	builds := map[string]any{"imageBuilds": true, "dropCapabilities": true, "user": "1001", "processSandbox": true, "swapMb": 5000,
		"tmpfs": []any{tmpfs("/go-tmp", 600), tmpfs("/more", 600)}} // the swap is no memory of the node, and two that are not full at once fit
	put(t, e, cid(1), request(600, builds))
	put(t, e, cid(2), request(400, map[string]any{"swapMb": 0, "tmpfs": []any{}, "processSandbox": false}))
	put(t, e, cid(1), request(600, builds)) // the same again
	list := alpha.take(t)
	if s := list.Containers[0].Spec; list.Containers[0].Generation != 1 || !s.ProcessSandbox || s.SwapMb != 5000 || !slices.Equal(s.Tmpfs, []wantedTmpfs{{"/go-tmp", 600}, {"/more", 600}}) {
		t.Errorf("%+v", list.Containers[0])
	}
	var raw struct {
		Containers []struct{ Spec map[string]any }
	}
	e.Must(t, "", "GET", wantedPath, nil, &raw, alpha.headers(t)...)
	for _, name := range []string{"tmpfs", "swapMb", "processSandbox"} {
		if _, there := raw.Containers[1].Spec[name]; there || raw.Containers[0].Spec[name] == nil {
			t.Errorf("%s: %+v", name, raw.Containers)
		}
	}

	// Less memory than a tmpfs is no other container, and no reason to refuse.
	e.Must(t, testkit.Admin, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 300}, nil)
	if c := alpha.take(t).Containers[0]; c.Generation != 1 || c.MemoryMb != 300 || c.Spec.SwapMb != 5000 {
		t.Errorf("%+v", c)
	}
	builds["swapMb"] = 100
	if c := put(t, e, cid(1), request(600, builds)); c.Generation != 2 {
		t.Errorf("another swap: generation %d", c.Generation)
	}
}

func TestWrongTmpfsSwapAndSandbox(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.abilities = []string{"swap", "tmpfs", "process-sandbox"}
	alpha.report(t)
	many := []any{}
	for range 65 {
		many = append(many, tmpfs("/x", 1))
	}
	for name, c := range map[string]struct {
		change map[string]any
		names  string
	}{
		"relative":          {map[string]any{"tmpfs": []any{tmpfs("/ok", 1), tmpfs("go-tmp", 1)}}, "tmpfs[1]"},
		"not shortest":      {map[string]any{"tmpfs": []any{tmpfs("/go-tmp/", 1)}}, "tmpfs[0]"},
		"the root":          {map[string]any{"tmpfs": []any{tmpfs("/", 1)}}, "tmpfs[0]"},
		"without a size":    {map[string]any{"tmpfs": []any{map[string]any{"path": "/go-tmp"}}}, "sizeMb of tmpfs[0]"},
		"larger than all":   {map[string]any{"tmpfs": []any{tmpfs("/go-tmp", 101)}}, "sizeMb of tmpfs[0]"},
		"twice":             {map[string]any{"tmpfs": []any{tmpfs("/go-tmp", 1), tmpfs("/go-tmp", 2)}}, "tmpfs[1]"},
		"at a volume":       {map[string]any{"tmpfs": []any{tmpfs("/work", 1)}, "volumes": []any{map[string]any{"name": "work", "path": "/work"}}}, "volumes"},
		"at a shared one":   {map[string]any{"tmpfs": []any{tmpfs("/work", 1)}, "sharedVolumes": []any{map[string]any{"name": "work", "path": "/work"}}}, "sharedVolumes"},
		"/dev/shm":          {map[string]any{"tmpfs": []any{tmpfs("/dev/shm", 1)}}, "sharedMemoryMb"},
		"in /proc":          {map[string]any{"tmpfs": []any{tmpfs("/proc/x", 1)}}, "tmpfs[0]"},
		"too many":          {map[string]any{"tmpfs": many}, "tmpfs"},
		"negative swap":     {map[string]any{"swapMb": -1}, "swapMb"},
		"much swap":         {map[string]any{"swapMb": 1048577}, "swapMb"},
		"sandbox alone":     {map[string]any{"processSandbox": true}, "processSandbox"},
		"sandbox no builds": {map[string]any{"processSandbox": true, "imageBuilds": false, "dropCapabilities": true, "user": "1001"}, "processSandbox"},
	} {
		t.Run(name, func(t *testing.T) {
			if text := says(t, e, 400, "invalid-request", "PUT", containersPath+"/"+cid(1), request(100, c.change)); !strings.Contains(text, c.names) {
				t.Errorf("%q does not name %s", text, c.names)
			}
		})
	}
	at := map[string]any{"directories": []any{directory("/srv/qits/a", "/work")}, "tmpfs": []any{tmpfs("/work", 1)}}
	e.Refused(t, 400, "invalid-request", ofQits, "PUT", containersPath+"/"+cid(1), request(100, at))
	if n := count(t, e, "container"); n != 0 {
		t.Errorf("%d are kept", n)
	}
}

// An agent that does not know a field would leave it out without a word.
func TestAnAgentThatLacksAnAbility(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	one := containersPath + "/" + cid(1)
	fields := map[string]map[string]any{
		"tmpfs":                {"tmpfs": []any{tmpfs("/go-tmp", 10)}},
		"swap":                 {"swapMb": 10},
		"process-sandbox":      {"processSandbox": true, "imageBuilds": true, "dropCapabilities": true, "user": "1001"},
		"keep-on-pull-failure": {"keepOnPullFailure": true},
	}
	for ability, more := range fields {
		for _, node := range []string{"alpha", ""} { // also when the service chooses
			body := request(100, more)
			if node != "" {
				body["node"] = node
			}
			if text := says(t, e, 409, "node-unfit", "PUT", one, body); !strings.Contains(text, ability) || !strings.Contains(text, "alpha") || !strings.Contains(text, "needs an update") {
				t.Errorf("%s on %q: %q", ability, node, text)
			}
		}
	}
	put(t, e, cid(9), request(100, map[string]any{"swapMb": 0})) // needs nothing

	// The one that can gets it, though it has less memory. When that is full, it is a question of space.
	beta := withDocker(t, e, 2, "beta", 1000)
	beta.abilities = []string{"tmpfs"}
	beta.report(t)
	if c := put(t, e, cid(1), request(100, fields["tmpfs"])); c.Node.Target != "beta" {
		t.Fatalf("it is on %s", c.Node.Target)
	}
	e.Refused(t, 409, "no-space", testkit.Admin, "PUT", containersPath+"/"+cid(2), request(2000, fields["tmpfs"]))
	if text := says(t, e, 409, "node-unfit", "PUT", one, request(100, fields["swap"])); !strings.Contains(text, "swap") {
		t.Errorf("%q", text)
	}

	// Its agent was put back to an old release: a start is refused, a change of the memory is not.
	beta.abilities = nil
	beta.report(t)
	e.Must(t, testkit.Admin, "PUT", one+"/memory", map[string]any{"memoryMb": 200}, nil)
	e.Must(t, testkit.Admin, "POST", one+"/stop", nil, nil)
	e.Refused(t, 409, "node-unfit", testkit.Admin, "POST", one+"/start", nil)
	alpha.abilities = []string{"tmpfs"} // a place never moves
	alpha.report(t)
	e.Refused(t, 409, "node-unfit", testkit.Admin, "POST", one+"/start", nil)
	beta.abilities = []string{"tmpfs"}
	beta.report(t)
	e.Must(t, testkit.Admin, "POST", one+"/start", nil, nil)
}
