package bus

import (
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-eventstream-golib/eventrule"
)

// Every event of this service, and who acts on it (qits-5566).
func TestWhatMayGoOnQitsEvents(t *testing.T) {
	eventrule.Check(t, keep, map[string]eventrule.Event{
		DeviceRemoved:             {Kind: eventrule.Outcome, ActedOnBy: "qits-idp, which ends the sessions of that device"},
		DirectConnectionSuggested: {Kind: eventrule.Request, ActedOnBy: "the desk in qits-projects, which is told and accepts or dismisses the suggestion"},
		NodesChanged:              {Kind: eventrule.Tolerated, ActedOnBy: "nobody: open pages read again. It goes once they follow GET /nodes/api/live?of=nodes (nodes-104)"},
		nodes.NodeLost:            {Kind: eventrule.Outcome, ActedOnBy: "the desk in qits-projects, which is told and looks after what ran there"},
		nodes.NodeBack:            {Kind: eventrule.Outcome, ActedOnBy: "the desk in qits-projects, which is told"},
		nodes.NodeMaintenanceStarted: {Kind: eventrule.Outcome, ActedOnBy: "the desk in qits-projects, for which a loss is no outage until the end",
			Although: map[string]string{"Started": "it is a decision of a person that holds for hours, and it is told once"}},
		nodes.NodeMaintenanceEnded: {Kind: eventrule.Outcome, ActedOnBy: "the desk in qits-projects, for which a loss is an outage again"},
		nodes.NodeOomKilled:        {Kind: eventrule.Outcome, ActedOnBy: "the desk in qits-projects, which is told and has the memory raised"},
	})
}
