package control

import "time"

// Volume kinds in ReportedManaged.
const (
	ManagedVolumeContainer = "container"
	ManagedVolumeShared    = "shared"
	ManagedVolumeService   = "service"
	ManagedVolumeMirror    = "mirror"
)

// ReportedManaged is what the agent manages of the platform in Docker on this node.
// Foreign objects are excluded, and a secret carries only its name.
type ReportedManaged struct {
	Images  []ManagedImage  `json:"images"`
	Volumes []ManagedVolume `json:"volumes"`
	Configs []ManagedConfig `json:"configs"`
	Secrets []ManagedSecret `json:"secrets"`
	// LookedAt is when the agent began the look that found this.
	LookedAt *time.Time `json:"lookedAt,omitempty"`
}

// ManagedImage is a platform Docker image present on the node.
type ManagedImage struct {
	ID         string  `json:"id"`
	Repository string  `json:"repository"`
	Tag        string  `json:"tag"`
	Digest     *string `json:"digest"`
	// Tags and Digests are all full names of the image. Repository, Tag and Digest are one of each.
	Tags       []string   `json:"tags,omitempty"`
	Digests    []string   `json:"digests,omitempty"`
	SizeBytes  int64      `json:"sizeBytes"`
	CreatedAt  *time.Time `json:"createdAt"`
	Containers int32      `json:"containers"`
}

// ManagedVolume is a platform Docker volume present on the node.
type ManagedVolume struct {
	Name       string   `json:"name"`
	Driver     string   `json:"driver"`
	Mountpoint string   `json:"mountpoint"`
	SizeBytes  *int64   `json:"sizeBytes"`
	Unused     bool     `json:"unused"`
	Kind       string   `json:"kind"`
	UsedBy     []string `json:"usedBy"`
}

// ManagedConfig is a platform Docker Swarm config visible on a manager node.
type ManagedConfig struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	CreatedAt *time.Time `json:"createdAt"`
	UpdatedAt *time.Time `json:"updatedAt"`
	UsedBy    []string   `json:"usedBy"`
}

// ManagedSecret is a platform Docker Swarm secret visible on a manager node.
// Only its name is ever reported; never an id, label, or value.
type ManagedSecret struct {
	Name string `json:"name"`
}
