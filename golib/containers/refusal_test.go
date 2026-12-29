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

// Of three nodes two have /dev/kvm: what is free on the third one never helps, with a number and without one.
func TestOnlySomeNodesCount(t *testing.T) {
	free, need := int64(9000), int64(1500)
	node := func(id string) Node { return Node{ID: id, FreeMemoryMb: &free} }
	r := Refusal{Code: CodeNoSpace, Node: "b", Nodes: []string{"b", "c"}, FreeMemoryNeededMb: &need}
	for id, want := range map[string]bool{"a": false, "b": true, "c": true} {
		if r.MayFit(node(id)) != want || r.Counts(node(id)) != want {
			t.Errorf("%s: not %t", id, want)
		}
	}
	r.FreeMemoryNeededMb = nil
	if r.MayFit(node("b")) || !r.Counts(node("b")) || r.Counts(node("a")) {
		t.Error("without a number only Counts says something")
	}
}

// A node in maintenance has no free memory for anybody, so who waits as ever neither asks again and again nor gives up.
func TestMayFitAfterAMaintenance(t *testing.T) {
	raw, err := os.ReadFile("../../golden-masters/a-node-in-maintenance-asked-by-an-admin/putContainer.json")
	if err != nil {
		t.Skip("no recordings here: ", err)
	}
	var r Refusal
	if err := json.Unmarshal(raw, &r); err != nil || r.Code != CodeNoSpace || r.FreeMemoryNeededMb == nil || len(r.Maintenance) != 1 || r.Maintenance[0].Until == nil {
		t.Fatalf("%s: %v", raw, err)
	}
	free := int64(4096)
	at := r.Maintenance[0].Node.ID
	if r.MayFit(Node{ID: at, Maintenance: &Maintenance{}}) {
		t.Error("it does not fit while the maintenance holds")
	}
	if !r.MayFit(Node{ID: at, FreeMemoryMb: &free}) {
		t.Error("it fits when the maintenance has ended")
	}
}
