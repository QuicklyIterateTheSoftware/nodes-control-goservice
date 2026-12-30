package bus

import (
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib/eventrule"
)

// Every event of this service, and who acts on it (qits-5566).
func TestWhatMayGoOnQitsEvents(t *testing.T) {
	eventrule.Check(t, keep, map[string]eventrule.Event{
		DeviceRemoved:             {Kind: eventrule.Outcome, ActedOnBy: "qits-idp, which ends the sessions of that device"},
		DirectConnectionSuggested: {Kind: eventrule.Request, ActedOnBy: "the desk in qits-projects, which is told and accepts or dismisses the suggestion"},
		NodesChanged:              {Kind: eventrule.Tolerated, ActedOnBy: "nobody: open pages read again. It goes once they follow GET /nodes/api/live?of=nodes (nodes-104)"},
	})
}
