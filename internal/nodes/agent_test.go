package nodes_test

import (
	"errors"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// A report whose signer is replaced between the check of its token and the write is refused.
func TestAReportOfTheSignerBefore(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "box")
	e.Join(t, "box", "box")
	agent, err := e.Nodes.Authenticate(t.Context(), testkit.Sign(t, "box", e.Claims(testkit.ID(1))), nodes.Call{}, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	body := testkit.JoinBody(e.Token(t, "box"), "box")
	body["signingKey"] = testkit.SigningKey("its next agent")
	e.Must(t, "", "POST", "/join", body, nil)
	err = e.Nodes.Report(t.Context(), agent, apigen.AgentReport{AgentVersion: "dev", Port: 1, Wsl2Nat: false, Addresses: nil, Paths: nil})
	if !errors.Is(err, nodes.ErrAgentRefused) {
		t.Errorf("got %v", err)
	}
}
