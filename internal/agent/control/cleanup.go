package control

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode"
)

// WantedCleanup is what the agent looks for by itself on its machine: what has not been used for some time.
type WantedCleanup struct {
	// Remove lets it remove what is due. Without it the agent only reports.
	Remove           bool  `json:"remove"`
	UnusedForSeconds int64 `json:"unusedForSeconds"`
	// ImagePrefixes are how the names of the platform's own images begin. Only an image that has no other name is one of them.
	ImagePrefixes []string `json:"imagePrefixes"`
	// RegistryPrefix is how all names begin that came through the platform's registry, "" when that is not known.
	RegistryPrefix string `json:"registryPrefix"`
	// Networks are the names and IDs of the networks that something needs of which this Docker may know nothing. nil: this node does not act for its swarm, or the control service is from before this
	// field and knows no networks in a report.
	Networks []string `json:"networks"`
	// KeepNetworks is true when another node of the swarm cannot be asked what its containers use: the agent stops counting unused time for networks and removes none.
	KeepNetworks bool `json:"keepNetworks,omitempty"`
	// Run is a clean-up that somebody asked for, nil for none. It happens once.
	Run *WantedCleanupRun `json:"run,omitempty"`
}

// WantedCleanupRun is one more look with a shorter time. With Remove what is due by that time goes; without it, it is only reported.
type WantedCleanupRun struct {
	ID               string `json:"id"`
	Remove           bool   `json:"remove"`
	UnusedForSeconds int64  `json:"unusedForSeconds"`
}

// The bounds of UnusedForSeconds of a run. The least is the pause between two looks: with less, an image would go that was pulled just now and is about to be used.
const (
	minRunUnused = 10 * 60
	maxRunUnused = 30 * 24 * 3600
)

// maxUnused is a hundred years, in seconds: more is a mistake.
const maxUnused = 100 * 365 * 24 * 3600

// parseCleanup gives nil, with which nothing is cleaned, for whatever is not wholly right. The rest of the list counts all the same: the containers must not wait for this.
func parseCleanup(raw json.RawMessage) *WantedCleanup {
	var c *WantedCleanup
	if len(raw) == 0 || json.Unmarshal(raw, &c) != nil || c == nil {
		return nil
	}
	// With an empty prefix every image of the machine would be one of the platform's.
	bad := func(prefix string) bool { return prefix == "" || strings.ContainsFunc(prefix, unicode.IsSpace) }
	if c.UnusedForSeconds <= 0 || c.UnusedForSeconds > maxUnused || len(c.ImagePrefixes) == 0 || slices.ContainsFunc(c.ImagePrefixes, bad) {
		return nil
	}
	if bad(c.RegistryPrefix) {
		c.RegistryPrefix = ""
	}
	if r := c.Run; r != nil && (!uuidForm.MatchString(r.ID) || r.UnusedForSeconds < minRunUnused || r.UnusedForSeconds > maxRunUnused) {
		c.Run = nil
	}
	return c
}

// ReportedCleanup is what the agent finds unused, and what it has removed.
type ReportedCleanup struct {
	// LookedAt is the last complete look, nil before the first.
	LookedAt *time.Time `json:"lookedAt"`
	// Found are the platform's images, the stopped containers that nobody knows, and the networks that an agent made for services, by state, name and id.
	Found []FoundThing `json:"found"`
	// Others are nil before the first look.
	Others *OtherImages `json:"others"`
	// Removals are of the last 30 days, the newest first.
	Removals []CleanupRemoval `json:"removals"`
	// Run is the run that the wanted list names, nil for none and until the agent has begun it. A control service that names none may be from before them.
	Run *ReportedCleanupRun `json:"run,omitempty"`
}

// The states of a run.
const (
	RunRunning = "running"
	RunDone    = "done"
	RunStopped = "stopped" // before it was through: Problem says why
)

// ReportedCleanupRun is how a run does. Nobody changes one that is reported: each change makes another one.
type ReportedCleanupRun struct {
	ID    string `json:"id"`
	State string `json:"state"`
	// LookedAt is nil until it has looked. Things are what was due then, in the order in which they go.
	LookedAt   *time.Time        `json:"lookedAt"`
	Things     []CleanupDueThing `json:"things"`
	Removed    int64             `json:"removed"`
	FreedBytes int64             `json:"freedBytes"`
	Failed     int64             `json:"failed"`
	Problem    *string           `json:"problem"`
}

// CleanupDueThing is an image or a container that was due at the look of a run.
type CleanupDueThing struct {
	Kind             string `json:"kind"`
	ID               string `json:"id"` // Docker's
	Name             string `json:"name"`
	OwnBytes         *int64 `json:"ownBytes"`
	UnusedForSeconds int64  `json:"unusedForSeconds"`
}

// What a FoundThing and a CleanupRemoval are of.
const (
	CleanupImage     = "image"
	CleanupContainer = "container"
	CleanupNetwork   = "network"
)

// The states of a FoundThing.
const (
	CleanupInUse    = "in-use"
	CleanupPrevious = "previous" // it stays for a way back
	CleanupNewest   = "newest"   // of its repository: it stays longer
	CleanupWaiting  = "waiting"
	CleanupDue      = "due"
)

// FoundThing is an image, a container or a network that the agent looks after.
type FoundThing struct {
	Kind string `json:"kind"`
	ID   string `json:"id"` // Docker's
	Name string `json:"name"`
	// SizeBytes is the whole, OwnBytes what a removal would free; nil when that is not known.
	SizeBytes        *int64 `json:"sizeBytes"`
	OwnBytes         *int64 `json:"ownBytes"`
	State            string `json:"state"`
	UnusedForSeconds int64  `json:"unusedForSeconds"`
}

// OtherImages are those that the agent never removes, and only as numbers: the name of a person's image never leaves the machine.
type OtherImages struct {
	// Mirrored came through the platform's registry, Foreign are all the rest.
	Mirrored ImageTotal `json:"mirrored"`
	Foreign  ImageTotal `json:"foreign"`
}

// ImageTotal is how many images there are, and how large they are together.
type ImageTotal struct {
	Count     int64 `json:"count"`
	SizeBytes int64 `json:"sizeBytes"`
}

// CleanupRemoval is something that was removed, or could not be: then Problem says why, for people.
type CleanupRemoval struct {
	ID         string    `json:"id"` // the agent's own, the same for all tries
	Kind       string    `json:"kind"`
	Name       string    `json:"name"`
	At         time.Time `json:"at"`
	FreedBytes *int64    `json:"freedBytes"`
	Problem    *string   `json:"problem"`
}

// The largest of ReportedCleanup that the service takes; the lengths are in characters.
const (
	MaxCleanupFound    = 1000
	MaxCleanupRemovals = 200
	MaxCleanupName     = 512
	MaxCleanupProblem  = 1000
)
