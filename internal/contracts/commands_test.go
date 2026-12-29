package contracts_test

import (
	"os"
	"slices"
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

// TestTheTableOfAMirrorSaysWhatAResetWaitsFor: the help of the reset sends people there (nodes-110).
func TestTheTableOfAMirrorSaysWhatAResetWaitsFor(t *testing.T) {
	doc, err := os.ReadFile("../../docs/openapi.yml")
	if err != nil {
		t.Fatal(err)
	}
	commands, err := actions.ReadActions(doc)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, command := range commands {
		switch command.OperationID {
		case "listMirrors", "getNodeMirror", "putNodeMirror", "resetNodeMirror", "deleteMirrorReset":
			seen++
			if !slices.Contains(command.Output.Columns, "reported.resetWaits") {
				t.Errorf("the table of qits %s has only %q", command.Command, command.Output.Columns)
			}
		}
	}
	if seen != 5 {
		t.Errorf("%d of 5 commands are there", seen)
	}
}
