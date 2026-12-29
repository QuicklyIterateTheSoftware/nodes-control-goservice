package services

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	notesVersion = 1
	maxNotes     = 64 << 20
	// notesKept is how long the notes of a service are kept that no list has and that is not there. The list can come back: from a backup of the control service, for example.
	notesKept = 30 * 24 * time.Hour
)

// note is what Swarm does not tell of a service, and what a restart of the agent must not lose. No secret is in it.
type note struct {
	// Generation is the last one that was begun here, and Operation what it is. It is written before anything else is done for it.
	Generation int64     `json:"generation,omitempty"`
	Operation  string    `json:"operation,omitempty"`
	Begun      time.Time `json:"begun,omitzero"`
	// Within is the time that it has from Docker's answer on, Monitor how long Swarm watches it after that, and Secrets are the names of its secret variables.
	Within  time.Duration `json:"within,omitempty"`
	Monitor time.Duration `json:"monitor,omitempty"`
	Secrets []string      `json:"secrets,omitempty"`
	// Content is the key of the image that the service had when it began, before the pull could change what the name means.
	Content string `json:"content,omitempty"`
	Digest  string `json:"digest,omitempty"`
	// Deployed is the digest of the last image that was sent.
	Deployed string `json:"deployed,omitempty"`
	// Image is the one that Docker was given with this generation, and ImageBefore the one that it should have had before: another one is by somebody else. "" is not known.
	Image       string `json:"image,omitempty"`
	ImageBefore string `json:"imageBefore,omitempty"`
	// Local: the registry did not give the image, and the one that is here was taken. Nil until there is one.
	Local *bool `json:"local,omitempty"`

	// Sending: right after this was written, Docker was asked. Before is how the service was then. Without Accepted nobody knows whether Docker heard it.
	Sending  bool   `json:"sending,omitempty"`
	Before   before `json:"before,omitzero"`
	Accepted bool   `json:"accepted,omitempty"`
	// Kept: what was sent leaves the tasks as they are. Ports: it replaces them only because of the ports, which a task does not show.
	Kept  bool `json:"kept,omitempty"`
	Ports bool `json:"ports,omitempty"`
	// Adopted: another manager began it, or notes of it were lost.
	Adopted bool `json:"adopted,omitempty"`
	// Until is when its time is over. It gets more of it once when Swarm is rolling back then (Longer), and once when Swarm is only watching it any more (Watched).
	Until   time.Time `json:"until,omitzero"`
	Longer  bool      `json:"longer,omitempty"`
	Watched bool      `json:"watched,omitempty"`
	// Message is what Swarm said when it began to roll back. It says something else at the end.
	Message string `json:"message,omitempty"`

	// Result is nil until it is decided. Of one that the control service has, only the outcome is kept.
	Result *control.ServiceResult `json:"result,omitempty"`

	// Docker is the ID of the last service in Swarm, and Node the one that it has its data on.
	Docker string `json:"docker,omitempty"`
	Node   string `json:"node,omitempty"`
	// Leaving are the IDs of services that were removed and whose tasks have to end.
	Leaving []string `json:"leaving,omitempty"`
	// Unlisted is since when no list has it.
	Unlisted time.Time `json:"unlisted,omitzero"`
}

// before is a service before it was changed.
type before struct {
	Service string    `json:"service,omitempty"`
	Version uint64    `json:"version,omitempty"`
	Started time.Time `json:"started,omitzero"` // of its last update
	Tasks   []string  `json:"tasks,omitempty"`
}

// open says that a generation has begun and is not decided.
func (n *note) open() bool { return n.Generation > 0 && n.Result == nil }

// lasting is what stays of a note when another generation begins.
func (n *note) lasting() note { return note{Docker: n.Docker, Node: n.Node, Deployed: n.Deployed} }

// notes are those of all services, in one file.
type notes struct {
	file string

	mu sync.Mutex // also of the file
	of map[string]note
}

type notesFile struct {
	Version  int             `json:"version"`
	Services map[string]note `json:"services"`
}

// loadNotes reads the file. One that cannot be read now is an error: without it a version could be tried twice. One that is damaged is lost: what the control service has as begun or
// settled is not tried again all the same.
func loadNotes(dir string, log *slog.Logger) (*notes, error) {
	n := &notes{file: filepath.Join(dir, "services.state"), of: map[string]note{}}
	raw, err := statefile.Read(n.file, maxNotes)
	var broken *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return n, nil
	case errors.As(err, &broken):
		return nil, err
	}
	var doc notesFile
	if err == nil {
		err = json.Unmarshal(raw, &doc)
	}
	if err != nil || doc.Version != notesVersion || doc.Services == nil {
		// Not the error's text: it can quote the file.
		log.Error("the notes about the services are damaged: what is under way counts as begun by somebody else", "file", n.file)
		if len(raw) > 0 {
			if err := statefile.Write(n.file+".damaged", raw); err != nil {
				log.Warn("the damaged notes cannot be kept", "error", err)
			}
		}
		return n, nil
	}
	n.of = doc.Services
	return n, nil
}

func (n *notes) get(id string) note {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.of[id]
}

// put writes the note of a service, on disk first. After an error it is as before.
func (n *notes) put(id string, one note) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if reflect.DeepEqual(n.of[id], one) {
		return nil
	}
	next := maps.Clone(n.of)
	next[id] = one
	if reflect.DeepEqual(one, note{}) {
		delete(next, id)
	}
	return n.write(next)
}

func (n *notes) write(next map[string]note) error {
	raw, err := json.Marshal(notesFile{notesVersion, next})
	if err != nil {
		return err
	}
	if err := statefile.Write(n.file, raw); err != nil {
		return err
	}
	n.of = next
	return nil
}

// prune forgets, after a while, what nobody has any more.
func (n *notes) prune(known func(id string) bool, now time.Time) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	next, changed := maps.Clone(n.of), false
	for id, one := range n.of {
		switch {
		case known(id) == one.Unlisted.IsZero():
			if one.Unlisted.IsZero() || now.Sub(one.Unlisted) <= notesKept {
				continue
			}
			delete(next, id)
		case known(id):
			one.Unlisted = time.Time{}
			next[id] = one
		default:
			one.Unlisted = now.UTC()
			next[id] = one
		}
		changed = true
	}
	if !changed {
		return nil
	}
	return n.write(next)
}

// leaving are the services of which tasks may still run after their removal.
func (n *notes) leaving() (ids []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, one := range n.of {
		if len(one.Leaving) > 0 {
			ids = append(ids, id)
		}
	}
	return ids
}
