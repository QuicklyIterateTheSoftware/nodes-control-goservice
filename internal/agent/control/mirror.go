package control

import (
	"encoding/json"
	"strings"
	"time"
)

// Who runs the mirror of a node. MirrorAgent and MirrorRunner are what the control service wants; the others are only reported.
const (
	MirrorAgent   = "agent"
	MirrorRunner  = "runner" // the one of qits-system
	MirrorNobody  = "none"
	MirrorForeign = "other"
)

// MirrorEnvironment begins the names of all settings of the mirror.
const MirrorEnvironment = "QITS_MIRROR_NODE_"

// WantedMirror is the mirror of this node for git, packages and images, as the agent is to run it. A list has none for a node that was never switched.
type WantedMirror struct {
	// Manager is MirrorAgent, or MirrorRunner: then the agent gives a mirror that it has back.
	Manager string `json:"manager"`
	Image   string `json:"image"`
	// Environment is without its addresses and its directories, which the agent knows, and without the secrets.
	Environment map[string]string `json:"environment"`
	SecretNames []string          `json:"secretNames"`
	// Sealed is as in WantedContainer: nil until the service knows the key of this node.
	Sealed    *string `json:"sealed"`
	SealedFor *string `json:"sealedFor"`
	// Resets are how often each part was to be emptied so far.
	Resets MirrorResets `json:"resets"`
}

// MirrorResets counts for each part of the mirror.
type MirrorResets struct {
	Git      int64 `json:"git"`
	Packages int64 `json:"packages"`
	Images   int64 `json:"images"`
}

// Of is the count of a part: git, packages or images.
func (r MirrorResets) Of(part string) int64 {
	switch part {
	case "git":
		return r.Git
	case "packages":
		return r.Packages
	case "images":
		return r.Images
	}
	return 0
}

// parseMirror gives nil for one that is not there or cannot be used: then the agent goes on with what runs, and changes nothing.
func parseMirror(raw json.RawMessage) *WantedMirror {
	var m *WantedMirror
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil || m == nil {
		return nil
	}
	if m.Manager != MirrorAgent && m.Manager != MirrorRunner || !image(m.Image) || len(m.Environment) > maxEntries || checkSealed(m.SecretNames, m.Sealed, m.SealedFor) != nil {
		return nil
	}
	for name, value := range m.Environment {
		if !variable(name) || !strings.HasPrefix(name, MirrorEnvironment) || !text(value) {
			return nil
		}
	}
	for _, name := range m.SecretNames {
		if !strings.HasPrefix(name, MirrorEnvironment) {
			return nil
		}
	}
	return m
}

// The states of a ReportedMirror.
const (
	MirrorServes   = "serves"   // all parts
	MirrorPartly   = "partly"   // some parts
	MirrorStarting = "starting" // none yet, and it was started a moment ago
	MirrorDown     = "down"
	MirrorAbsent   = "absent"
	MirrorUnknown  = "unknown" // Docker does not answer, or nobody has looked
)

// ReportedMirror is the mirror of the node as the agent sees it, whoever runs it.
type ReportedMirror struct {
	Manager   string  `json:"manager"`
	State     string  `json:"state"`
	Container string  `json:"container"`
	Image     *string `json:"image"`
	// StartedAt is nil when it does not run.
	StartedAt *time.Time `json:"startedAt"`
	// Client is the client id of a mirror of this agent.
	Client *string `json:"client"`
	// Addresses are nil while the networks whose gateways they are cannot be read.
	Addresses *MirrorAddresses `json:"addresses"`
	Serves    MirrorParts      `json:"serves"`
	// StatusVolume is the Docker volume with what the steps of releases are told; Directory has the repositories.
	StatusVolume string `json:"statusVolume"`
	Directory    string `json:"directory"`
	// Replacement is a change that waits, Failed an image that did not serve.
	Replacement *MirrorReplacement `json:"replacement"`
	Failed      *MirrorFailure     `json:"failed"`
	// Resets are those that the agent has done; ResetWaits is why one is not done yet.
	Resets     MirrorResets `json:"resets"`
	ResetWaits *string      `json:"resetWaits"`
	// Problem is for people.
	Problem *string `json:"problem"`
}

// MirrorAddresses are for containers of the node, on every network of it.
type MirrorAddresses struct {
	Git      string `json:"git"`
	Packages string `json:"packages"`
	Images   string `json:"images"`
}

// MirrorParts says of each part whether it is ready.
type MirrorParts struct {
	Git      bool `json:"git"`
	Packages bool `json:"packages"`
	Images   bool `json:"images"`
}

// All is whether every part is.
func (p MirrorParts) All() bool { return p.Git && p.Packages && p.Images }

// Any is whether one is.
func (p MirrorParts) Any() bool { return p.Git || p.Packages || p.Images }

// MirrorReplacement is a change of the mirror that waits for a moment in which no step runs. From Until on no step begins any more until it is done.
type MirrorReplacement struct {
	Image string     `json:"image"`
	Since time.Time  `json:"since"`
	Until *time.Time `json:"until"`
	Waits string     `json:"waits"`
}

// MirrorFailure is an image that did not serve. The one before runs again, and this one is not tried before Until.
type MirrorFailure struct {
	Image string    `json:"image"`
	Until time.Time `json:"until"`
	Why   string    `json:"why"`
}

// MaxMirrorText is how many characters each text of a ReportedMirror may have.
const MaxMirrorText = 1000
