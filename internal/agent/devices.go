package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/mesh"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// DevicesFile has where the devices were last, so that an agent that starts can call them: they do not know that it is a new one. It is a
// file of its own, since it changes often, and is there on the entrance only.
func DevicesFile(dir string) string { return filepath.Join(dir, "devices.json") }

const (
	// connected is how long after its last handshake a device counts as connected: WireGuard makes a new one every two minutes.
	connected = 3 * time.Minute
	// sameTime is how much later a device has to be seen to be worth a write and a report.
	sameTime = 5 * time.Minute
)

type devicesFile struct {
	Devices map[string]lastSeen `json:"devices"`
}

type lastSeen struct {
	At   netip.AddrPort `json:"at"`
	Seen time.Time      `json:"seen"`
}

// loadDevices gives nothing when the file cannot be read: then the devices call.
func loadDevices(dir string) (out []mesh.Client, err error) {
	raw, err := statefile.Read(DevicesFile(dir), maxState)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var f devicesFile
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read: %w", DevicesFile(dir), err)
	}
	for id, k := range f.Devices {
		out = append(out, mesh.Client{ID: id, At: k.At, Seen: k.Seen})
	}
	return out, nil
}

// keepDevices writes where the devices are when that is worth it, or in any case with last, and has it reported then.
func (a *agent) keepDevices(last bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mesh == nil {
		return
	}
	now, news := a.mesh.Clients(), last
	before := map[string]mesh.Client{}
	for _, k := range a.clients {
		before[k.ID] = k
	}
	f := devicesFile{Devices: map[string]lastSeen{}}
	for _, k := range now {
		was, known := before[k.ID]
		news = news || !known || was.At != k.At || k.Seen.Sub(was.Seen) >= sameTime
		if k.At.IsValid() && !k.Seen.IsZero() {
			f.Devices[k.ID] = lastSeen{k.At, k.Seen}
		}
	}
	if len(now) == 0 && len(before) == 0 || !news && len(now) == len(before) {
		return
	}
	var err error
	if len(now) == 0 {
		if err = os.Remove(DevicesFile(a.o.StateDir)); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else if raw, wrong := json.Marshal(f); wrong == nil {
		err = statefile.Write(DevicesFile(a.o.StateDir), raw)
	}
	if err != nil {
		a.o.Log.Warn("where the devices are cannot be kept; after a restart they come back a little later", "error", err)
	}
	a.clients = now
	a.soon()
}

// seenDevices are for the report. It has a.mu, as shares.
func (a *agent) seenDevices() (out []control.ReportedDevice) {
	for _, k := range a.mesh.Clients() {
		if !k.Seen.IsZero() {
			out = append(out, control.ReportedDevice{ID: k.ID, SeenAt: k.Seen})
		}
	}
	return out
}

// DevicesStatus is how many devices may come in here, and how many are connected.
type DevicesStatus struct {
	Registered int `json:"registered"`
	Connected  int `json:"connected"`
}

func (a *agent) devicesStatus() *DevicesStatus {
	all := a.mesh.Clients()
	if len(all) == 0 {
		return nil
	}
	s := &DevicesStatus{Registered: len(all)}
	for _, k := range all {
		if time.Since(k.Seen) < connected {
			s.Connected++
		}
	}
	return s
}
