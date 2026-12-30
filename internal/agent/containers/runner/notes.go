package runner

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"path/filepath"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	notesVersion = 1
	maxNotes     = 32 << 20
	// notesKept is how long the notes of a container are kept that no list has and that is not there. The list can come back:
	// from a backup of the control service, for example.
	notesKept = 30 * 24 * time.Hour
)

// run is one run of one container.
type run struct {
	Container string    `json:"container"`
	Started   time.Time `json:"started"`
}

func (a run) is(b run) bool {
	return a.Container != "" && a.Container == b.Container && a.Started.Equal(b.Started)
}

// note is what Docker does not tell of a container, and what a restart of the agent must not lose.
type note struct {
	// Made is the newest generation of which a container was made. It is written after the container is there and before it
	// is started. So one that ever ran is noted, and after a crash in between the container itself tells.
	Made int64 `json:"made,omitempty"`
	// Failed is a generation that could not be pulled, made or started, and Reason why, for people.
	// PullFailed is true when Failed was caused by pulling or reading the image before the old container was removed.
	Failed     int64  `json:"failed,omitempty"`
	Reason     string `json:"reason,omitempty"`
	PullFailed bool   `json:"pullFailed,omitempty"`
	// Exit is a run that ended by itself.
	Exit run `json:"exit,omitzero"`
	// Again is the start of the daemon after which the container was started again. That happens once for each.
	Again time.Time `json:"again,omitzero"`
	// Cleared is a generation whose stopped container was removed, because it held a volume that had to go.
	Cleared int64 `json:"cleared,omitempty"`
	// Unsure: the notes were lost. What they may have said is taken for said.
	Unsure bool `json:"unsure,omitempty"`
	// Unlisted is since when no list has it.
	Unlisted time.Time `json:"unlisted,omitzero"`
}

// notes are those of all containers, in one file.
type notes struct {
	file string
	log  *slog.Logger
	save func(path string, parts ...[]byte) error

	mu sync.Mutex // also of the file
	of map[string]note
	// lost: the file was damaged. missing: there was none, which is normal at the first start.
	lost, missing bool
}

type notesFile struct {
	Version    int             `json:"version"`
	Containers map[string]note `json:"containers"`
}

// loadNotes reads the file. One that cannot be read now is an error: without it containers would be run twice.
func loadNotes(dir string, log *slog.Logger, save func(path string, parts ...[]byte) error) (*notes, error) {
	if save == nil {
		save = statefile.Write
	}
	n := &notes{file: filepath.Join(dir, "containers.state"), log: log, save: save, of: map[string]note{}}
	raw, err := statefile.Read(n.file, maxNotes)
	var broken *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		n.missing = true
		return n, nil
	case errors.As(err, &broken):
		return nil, err
	}
	var doc notesFile
	if err == nil {
		err = json.Unmarshal(raw, &doc)
	}
	if err != nil || doc.Version != notesVersion || doc.Containers == nil {
		// Not the error's text: it can quote the file.
		log.Error("the notes about the containers are damaged: nothing is started or made again because of that, and what is not there counts as gone", "file", n.file)
		n.lost = true
		if len(raw) > 0 {
			if err := n.save(n.file+".damaged", raw); err != nil {
				log.Warn("the damaged notes cannot be kept", "error", err)
			}
		}
		return n, nil
	}
	n.of = doc.Containers
	return n, nil
}

func (n *notes) get(id string) note {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.of[id]
}

// change changes the note of a container, on disk first. After an error it is as before.
func (n *notes) change(id string, do func(*note)) error {
	return n.edit(func(of map[string]note) {
		one := of[id]
		do(&one)
		if one == (note{}) {
			delete(of, id)
			return
		}
		of[id] = one
	})
}

func (n *notes) edit(do func(map[string]note)) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	next := maps.Clone(n.of)
	do(next)
	if maps.Equal(next, n.of) {
		return nil
	}
	return n.write(next)
}

func (n *notes) write(next map[string]note) error {
	raw, err := json.Marshal(notesFile{notesVersion, next})
	if err != nil {
		return err
	}
	if err := n.save(n.file, raw); err != nil {
		return err
	}
	n.of = next
	return nil
}

// settle makes up for lost notes, once a list is there. there are the containers that Docker has, and wanted the generations
// that should not have ended.
func (n *notes) settle(there map[string]bool, wanted map[string]int64) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.lost && !n.missing {
		return nil
	}
	next := maps.Clone(n.of)
	for id, generation := range wanted {
		one := next[id]
		switch {
		case there[id]:
			one.Unsure = true
		case n.lost: // perhaps it ran, and somebody removed it
			one.Unsure, one.Made = true, generation
		default:
			continue
		}
		next[id] = one
	}
	if err := n.write(next); err != nil {
		return err
	}
	n.lost, n.missing = false, false
	return nil
}

// prune forgets, after a while, what nobody has any more.
func (n *notes) prune(known func(id string) bool, now time.Time) error {
	return n.edit(func(of map[string]note) {
		for id, one := range of {
			switch {
			case known(id):
				one.Unlisted = time.Time{}
			case one.Unlisted.IsZero():
				one.Unlisted = now.UTC()
			case now.Sub(one.Unlisted) > notesKept:
				delete(of, id)
				continue
			}
			of[id] = one
		}
	})
}
