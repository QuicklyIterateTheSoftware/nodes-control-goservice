package uses

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	fileVersion = 1
	maxFile     = 1 << 20
	// maxKept is how many trials are remembered; the oldest go first, but none that is on or still runs.
	maxKept = 500
)

// File has what became of each trial. It is a file of its own: the saved list says what an admin wants, and only this one what was tried
// at this machine. It is written before a route changes, so a crash can never leave more than is in it.
func File(dir string) string { return filepath.Join(dir, "uses.json") }

// kept is what is known of a trial, by its id.
type kept struct {
	Subnet netip.Prefix `json:"subnet"`
	// State is trial from its beginning, on once it is confirmed, or how it ended: failed, expired or stopped.
	State   string `json:"state"`
	Problem string `json:"problem,omitempty"`
	// Unlisted is a use that was on when it left the list. It goes on when the control service lists it again, as after an older release there.
	// It is no State: an older agent, put back after an update, reads this file too and reports what it finds there.
	Unlisted bool `json:"unlisted,omitempty"`
	// Key is the WireGuard key of the machine that shares, with which the way was tried.
	Key string    `json:"key,omitempty"`
	At  time.Time `json:"at"`
}

const trial = "trial"

// inUse reports whether routes may be there for it.
func (k kept) inUse() bool { return (k.State == trial || k.State == control.UseOn) && !k.Unlisted }

type document struct {
	Version int             `json:"version"`
	Uses    map[string]kept `json:"uses"`
}

// load gives an empty map with every error, and without one when there is no file yet.
func load(dir string) (map[string]kept, error) {
	raw, err := statefile.Read(File(dir), maxFile)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]kept{}, nil
	}
	if err != nil {
		return map[string]kept{}, err
	}
	var d document
	if err := json.Unmarshal(raw, &d); err != nil || d.Version != fileVersion || d.Uses == nil {
		return map[string]kept{}, fmt.Errorf("%s is damaged, or of another version", File(dir))
	}
	return d.Uses, nil
}

func save(dir string, all map[string]kept) error {
	if over := len(all) - maxKept; over > 0 {
		ended := slices.DeleteFunc(slices.Collect(maps.Keys(all)), func(id string) bool { return all[id].inUse() })
		slices.SortFunc(ended, func(a, b string) int { return all[a].At.Compare(all[b].At) })
		for _, id := range ended[:min(over, len(ended))] {
			delete(all, id)
		}
	}
	raw, err := json.MarshalIndent(document{fileVersion, all}, "", " ")
	if err != nil {
		return err
	}
	return statefile.Write(File(dir), raw)
}

// Off ends every use for a person at the machine, while the agent does not run. Only another trial of an admin brings one back. It returns
// how many of the list there were: what is not listed has no routes, whatever an older agent has left in the file.
func Off(dir string, listed []control.Use, now time.Time) (int, error) {
	all, _ := load(dir) // a damaged one knows of no use that is on
	n := 0
	end := func(id string, subnet netip.Prefix) {
		all[id] = kept{Subnet: subnet, State: control.UseStopped, Problem: "`nodes-agent use off` at this machine", At: now.UTC()}
	}
	for _, u := range listed {
		if k, known := all[u.ID]; !known || k.inUse() || k.Unlisted {
			end(u.ID, u.Subnet)
			n++
		}
	}
	for id, k := range all {
		if k.inUse() || k.Unlisted {
			end(id, k.Subnet)
		}
	}
	return n, save(dir, all)
}
