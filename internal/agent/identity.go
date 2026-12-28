package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/netip"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// Identity is who this machine is for the control service, for another process of the node: that one reads the state, and
// never writes it.
type Identity struct {
	// ID is that of the node, and Name its name, which may be empty.
	ID, Name string
	// Addresses are the last ones of the control service that the agent knew.
	Addresses []netip.Addr

	url, audience string
	key           ed25519.PrivateKey
}

// LoadIdentity reads the node's key and identity from stateDir, and the control service's address and audience from
// the root-only controlFile (migrating it once from state.json if absent on a node that joined before).
// It is ErrNotJoined before the first join.
func LoadIdentity(stateDir, controlFile string) (*Identity, error) {
	if controlFile == "" {
		return nil, errors.New("the control file path is empty")
	}
	s, err := Load(stateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotJoined
	}
	if err != nil {
		return nil, err
	}
	l, err := s.list()
	if err != nil {
		return nil, err
	}
	ctrl, err := EnsureControl(stateDir, controlFile)
	if err != nil {
		return nil, err
	}
	return &Identity{ID: l.Self.ID, Name: l.Self.Name, Addresses: s.Addresses, url: ctrl.URL, audience: ctrl.audience(), key: ed25519.NewKeyFromSeed(s.Signing)}, nil
}

// Same reports whether both make the same calls. The agent writes its state often, and mostly for other reasons.
func (i *Identity) Same(o *Identity) bool {
	return i != nil && o != nil && i.ID == o.ID && i.url == o.url && i.audience == o.audience && i.key.Equal(o.key)
}

// Calling is how an Identity reaches the control service. A nil field is the real thing, or none.
type Calling struct {
	Now     func() time.Time
	HTTP    *http.Client
	Outside Outside
	// Addresses are those to dial when no DNS answers, and Keep gets those that worked, when they are others.
	Addresses []netip.Addr
	Keep      func([]netip.Addr)
	// Through are the nodes to go through where the control service is not reached straight, the best first (Reached).
	Through func() []netip.Addr
}

// Client calls the control service as the agent does: straight, or through another node.
func (i *Identity) Client(c Calling) *control.Client {
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.HTTP == nil {
		l := newLine(c.Outside, c.Addresses, c.Keep)
		l.through = c.Through
		c.HTTP = l.client()
	}
	return &control.Client{Base: i.url, Audience: i.audience, HTTP: c.HTTP, Now: c.Now, ID: i.ID, Key: i.key}
}

// Reached are the nodes that the agent has a path to, as its status says, gateways first. Without a status of the last two
// minutes they are all that its list has.
func Reached(stateDir, runtimeDir string, now time.Time) (nodes []netip.Addr) {
	s, err := Load(stateDir)
	if err != nil {
		return nil
	}
	l, err := s.list()
	if err != nil {
		return nil
	}
	up, known := map[string]bool{}, false
	if raw, err := statefile.Read(StatusFile(runtimeDir), maxState); err == nil {
		var st struct {
			Paths     []control.Path `json:"paths"`
			WrittenAt time.Time      `json:"writtenAt"`
		}
		if json.Unmarshal(raw, &st) == nil && now.Sub(st.WrittenAt) < 2*time.Minute {
			known = true
			for _, p := range st.Paths {
				up[p.Peer] = p.Way != control.WayNone
			}
		}
	}
	for _, gateway := range []bool{true, false} {
		for _, p := range l.Peers {
			if p.Gateway == gateway && (up[p.ID] || !known) {
				nodes = append(nodes, p.Addr)
			}
		}
	}
	return nodes
}

// PauseAfter says how long to wait before the next call after one that ended with err, and 0 after a good one. pause is
// what it said last.
func PauseAfter(err error, pause *time.Duration) time.Duration { return pauseAfter(err, pause) }

// Wait waits, and reports whether ctx goes on.
func Wait(ctx context.Context, d time.Duration) bool { return wait(ctx, d) }

// EarlyPause is the time before the next call when the service answered at once that nothing changed.
const EarlyPause = firstPause
