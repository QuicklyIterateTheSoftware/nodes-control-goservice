package endtoend

import (
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

func TestADirectoryOfTheProject(t *testing.T) {
	const caller, source = "qits-workspaces of qits", "/srv/qits/workspaces/17"
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 4000)
	alpha.d.Load("app:1", enginetest.Image{})
	put := func(id string, create bool) {
		t.Helper()
		status, _, raw := w.Call(t, caller, "PUT", containersPath+"/"+id, request("app:1", 500,
			map[string]any{"directories": []any{map[string]any{"source": source, "path": "/workspace", "create": create}}}))
		_, _ = w.answers.Write(raw)
		if status != 201 {
			t.Fatalf("%d %s", status, raw)
		}
	}
	put(one, false)
	if c := w.reaches(one, "failed", 1); c.Problem == nil || !strings.Contains(*c.Problem, "the directory "+source+" is missing on this node") {
		t.Errorf("%+v", c)
	}
	put(two, true)
	w.reaches(two, "running", 1)
	m := alpha.of(two).Config.HostConfig.Mounts
	if len(m) != 1 || m[0].Type != "bind" || m[0].Source != source || m[0].Target != "/workspace" || m[0].ReadOnly {
		t.Errorf("%+v", m)
	}

	w.ask(202, "DELETE", containersPath+"/"+two, nil, nil)
	w.until("it is gone", func() bool { return w.unknown(two) })
	if alpha.of(two).ID != "" || !slices.Contains(alpha.d.Directories(), source) || len(w.orphans()) != 0 {
		t.Errorf("directories %q, orphans %+v", alpha.d.Directories(), w.orphans())
	}
}
