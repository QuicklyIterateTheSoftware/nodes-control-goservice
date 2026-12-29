package containers

import (
	"encoding/json"
	"os"
	"testing"
)

// The refusal is the recorded one: a container with 2048 MiB asks for 4096.
func TestMayFit(t *testing.T) {
	raw, err := os.ReadFile("../../golden-masters/a-running-container-on-a-node-without-free-memory-asked-by-an-admin/putContainerMemory.json")
	if err != nil {
		t.Skip("no recordings here: ", err)
	}
	var r Refusal
	if err := json.Unmarshal(raw, &r); err != nil || r.Code != CodeNoSpace || r.Node == "" || r.FreeMemoryNeededMb == nil || *r.FreeMemoryNeededMb != 2048 {
		t.Fatalf("%s: %v", raw, err)
	}
	node := func(id string, free int64) Node { return Node{ID: id, FreeMemoryMb: &free} }
	for _, c := range []struct {
		what string
		n    Node
		want bool
	}{
		{"what is more than it has", node(r.Node, 2048), true}, {"too little", node(r.Node, 2047), false}, {"another node", node("x", 9999), false}, {"an away one", Node{ID: r.Node}, false},
	} {
		if r.MayFit(c.n) != c.want {
			t.Errorf("%s: not %t", c.what, c.want)
		}
	}
	if r.Node = ""; !r.MayFit(node("x", 2048)) {
		t.Error("any node would do")
	}
	if (Refusal{Code: CodeTooLarge}).MayFit(node("x", 1<<20)) {
		t.Error("memory does not help here")
	}
}
