package control

import (
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"slices"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

// Devices is the network of the phones and WireGuard clients of people. It is none of the nodes', so none can pass as a node.
var Devices = wire.Devices

// DeviceRoute is what a device sends into its tunnel, by its config. A network outside of it is none for devices.
var DeviceRoute = netip.MustParsePrefix("10.231.0.0/16")

const maxDevices = 254

// Device is a phone or a WireGuard client that comes in at this node, the entrance.
type Device struct {
	ID   string
	Addr netip.Addr
	Key  string // its WireGuard public key, base64
}

// N is the last number of its address.
func (d Device) N() byte { return d.Addr.As4()[3] }

// readDevices reads those of the entrance. One that cannot be is left out, and nothing else changes. taken are the ids and keys of the nodes.
func readDevices(entries []json.RawMessage, taken map[any]bool) (out []Device) {
	for _, raw := range entries {
		var w struct {
			ID        string `json:"id"`
			Address   string `json:"address"`
			PublicKey string `json:"publicKey"`
		}
		if json.Unmarshal(raw, &w) != nil || !idForm.MatchString(w.ID) || len(out) == maxDevices {
			continue
		}
		d := Device{ID: w.ID, Key: w.PublicKey}
		key, err := base64.StdEncoding.Strict().DecodeString(w.PublicKey)
		if err != nil || len(key) != 32 || taken[d.ID] || taken["key "+d.Key] {
			continue
		}
		if d.Addr, err = netip.ParseAddr(w.Address); err != nil || !Devices.Contains(d.Addr) || d.N() == 0 || d.N() == 255 ||
			slices.ContainsFunc(out, func(o Device) bool { return o.ID == d.ID || o.Addr == d.Addr || o.Key == d.Key }) {
			continue
		}
		out = append(out, d)
	}
	return out
}
