package contracts

import (
	"os"
	"testing"
)

// It compares with pacts/nodes-agent_nodes-control-goservice.json, or writes that with QITS_GOLDEN_UPDATE=true. The
// service's own contract tests verify the file.
func TestPact(t *testing.T) {
	Pact(t, os.DirFS("../../..")).Run(t)
}
