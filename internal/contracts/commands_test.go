package contracts_test

import (
	"os"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/actions"
)

// TestNoCommandPrintsAToken: a command of the document is a tool of the MCP service, so its answer lands
// in a transcript. `qits nodes invite` is therefore written in the CLI.
func TestNoCommandPrintsAToken(t *testing.T) {
	doc, err := os.ReadFile("../../docs/openapi.yml")
	if err != nil {
		t.Fatal(err)
	}
	commands, err := actions.ReadActions(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) == 0 {
		t.Fatal("the document has no commands")
	}
	for _, command := range commands {
		if command.OperationID == "createJoinToken" {
			t.Errorf("qits %s would print a join token", command.Command)
		}
		switch command.OperationID {
		case "openTerminal", "listTerminals", "getTerminal", "closeTerminal":
			t.Errorf("terminal operation %s must not have x-qits-action (%s)", command.OperationID, command.Command)
		}
	}
}
