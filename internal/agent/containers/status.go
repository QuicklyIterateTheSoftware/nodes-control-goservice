package containers

import (
	"encoding/json"
	"path/filepath"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// Status is what `nodes-agent status` shows of this process. It has no secrets.
type Status struct {
	Version   string    `json:"version"`
	WrittenAt time.Time `json:"writtenAt"`
	// Docker is the version of the engine, empty when it does not answer.
	Docker string `json:"docker,omitempty"`
	// Swarm is the role of the engine: none, manager or worker.
	Swarm string `json:"swarm,omitempty"`
	// SwarmRange is what the networks of its swarm get their subnets from, for people, empty when that is not known.
	SwarmRange string `json:"swarmRange,omitempty"`
	// Wanted is the number of containers that should run, and Running how many of them do.
	Wanted  int `json:"wanted"`
	Running int `json:"running"`
	// Services is the number of swarm services that this node has to see to and that should run, and ServicesRunning how many of them have all their tasks: nil
	// while the swarm does not answer.
	Services        int  `json:"services,omitempty"`
	ServicesRunning *int `json:"servicesRunning,omitempty"`
	// Relay is how the relay of the network that this node shares does, empty when it shares none.
	Relay string `json:"relay,omitempty"`
	// Cleanup is nil from an agent that knows none.
	Cleanup *CleanupStatus `json:"cleanup,omitempty"`
	// Service is how the last question for the list went: ok, or what is wrong.
	Service     string    `json:"service"`
	LastContact time.Time `json:"lastContact,omitzero"`
}

// CleanupStatus is what the cleanup has done.
type CleanupStatus struct {
	// LookedAt is zero before the first look.
	LookedAt time.Time `json:"lookedAt,omitzero"`
	// Removed is how many things it has removed in the last 30 days, of the newest control.MaxCleanupRemovals, and FreedBytes how much that freed as far as it is known.
	Removed    int   `json:"removed"`
	FreedBytes int64 `json:"freedBytes"`
}

func cleanupStatus(r *control.ReportedCleanup) *CleanupStatus {
	if r == nil {
		return nil
	}
	st := &CleanupStatus{}
	if r.LookedAt != nil {
		st.LookedAt = *r.LookedAt
	}
	for _, one := range r.Removals {
		if one.Problem != nil {
			continue
		}
		st.Removed++
		if one.FreedBytes != nil {
			st.FreedBytes += *one.FreedBytes
		}
	}
	return st
}

// StatusFile is its file in the runtime directory.
func StatusFile(dir string) string { return filepath.Join(dir, "status.json") }

// ReadStatus reads it.
func ReadStatus(dir string) (*Status, error) {
	raw, err := statefile.Read(StatusFile(dir), 1<<20)
	if err != nil {
		return nil, err
	}
	st := &Status{}
	return st, json.Unmarshal(raw, st)
}
