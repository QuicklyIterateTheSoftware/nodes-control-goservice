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
	// deaf is how long the last list lets devices in without a word of the control service. After that a device that was stolen, and removed
	// meanwhile, must not come in by it, also not after a restart. The nodes stay: they have nobody else to tell them.
	deaf = 24 * time.Hour
)

type devicesFile struct {
	// Heard is when the control service last said that the list is still right.
	Heard   time.Time           `json:"heard"`
	Devices map[string]lastSeen `json:"devices"`
}

type lastSeen struct {
	At   netip.AddrPort `json:"at"`
	Seen time.Time      `json:"seen"`
}

// loadDevices gives nothing when the file cannot be read: then the devices come in after the first word of the control service, and call.
func loadDevices(dir string) (out []mesh.Client, heard time.Time, err error) {
	raw, err := statefile.Read(DevicesFile(dir), maxState)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, time.Time{}, nil
	}
	var f devicesFile
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%s cannot be read: %w", DevicesFile(dir), err)
	}
	for id, k := range f.Devices {
		out = append(out, mesh.Client{ID: id, At: k.At, Seen: k.Seen})
	}
	return out, f.Heard, nil
}

// hears notes that the list that is applied is right now.
func (a *agent) hears() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.heard = a.o.Now()
	if a.shut > 0 {
		select {
		case a.again <- struct{}{}:
		default:
		}
	}
}

// lets is the list as it counts now: without the devices when nobody has said for too long that it is right. It says whether that is
// another answer than the last one.
func (a *agent) lets() (l *control.List, other bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// By the clock on the wall, since the other one stops while a machine sleeps. One that was set back says nothing.
	age, shut := a.o.Now().Round(0).Sub(a.heard.Round(0)), 0
	if age >= deaf || age < -sameTime {
		shut = len(a.list.Self.Devices)
	}
	if other = (shut > 0) != (a.shut > 0); other && shut > 0 {
		a.o.Log.Warn("NO DEVICE IS LET IN until the control service answers: it could have removed one meanwhile", "lastHeard", a.heard, "devices", shut)
	} else if other {
		a.o.Log.Info("devices are let in again")
	}
	a.shut = shut
	if shut == 0 {
		return a.list, other
	}
	without := *a.list
	without.Self.Devices = nil
	return &without, other
}

// lookAtDevices lets them out or in when that has changed.
func (a *agent) lookAtDevices() error {
	l, other := a.lets()
	if !other {
		return nil
	}
	return a.mesh.Apply(l)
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
	f := devicesFile{Heard: a.heard, Devices: map[string]lastSeen{}}
	for _, k := range now {
		was, known := before[k.ID]
		news = news || !known || was.At != k.At || k.Seen.Sub(was.Seen) >= sameTime
		if k.At.IsValid() && !k.Seen.IsZero() {
			f.Devices[k.ID] = lastSeen{k.At, k.Seen}
		}
	}
	news = news || len(now) != len(before)
	if len(now) == 0 && len(before) == 0 || !news && a.heard.Sub(a.keptHeard) < sameTime {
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
	a.clients, a.keptHeard = now, a.heard
	if news {
		a.soon()
	}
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
	// Problem says why none is let in.
	Problem string `json:"problem,omitempty"`
}

func (a *agent) devicesStatus() *DevicesStatus {
	if a.shut > 0 {
		return &DevicesStatus{Registered: a.shut, Problem: "none is let in: the control service was not heard for 24 hours, and could have removed one"}
	}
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
