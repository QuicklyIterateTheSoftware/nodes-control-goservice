package nodes

import (
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// The configs of devices and the agent of the entrance have to mean the same network.
func TestTheRouteOfDevices(t *testing.T) {
	if control.DeviceRoute != deviceRoute {
		t.Errorf("the agent has %s, the configs %s", control.DeviceRoute, deviceRoute)
	}
}
