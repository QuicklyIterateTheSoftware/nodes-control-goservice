package server

import (
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

func TestTheLine(t *testing.T) {
	const private = "curl --proto '=https' -fsSL https://nodes.example.test/join/sh | sudo env QITS_NODES_TOKEN='a.b' sh"
	if got := lineFor("example.test", "nodes-control.example.test", "a.b", false); got != private {
		t.Error(got)
	}
	public := "curl --proto '=https' -fsSL https://public.qits.example.test/artifacts/public/cli/nodes-join/latest | sudo env QITS_NODES_TOKEN='a.b'" +
		" QITS_NODES_URL='" + control.OtherWay("https://nodes.example.test") + "' QITS_NODES_AUDIENCE='nodes-control.example.test'" +
		" QITS_NODES_FILES='https://public.qits.example.test/artifacts/public/cli' sh"
	if got := lineFor("example.test", "nodes-control.example.test", "a.b", true); got != public {
		t.Error(got)
	}
}
