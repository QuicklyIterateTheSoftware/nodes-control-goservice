package subnets

import (
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	notesVersion = 1
	maxNotes     = 1 << 20
	// notesKept is how many are kept. An id comes back only from a backup of the control service, and then it is one of the last.
	notesKept = 100
)

// note is of a new swarm that was taken up. It is written before Docker is asked, as running, and again with the result.
type note struct {
	ID          string    `json:"id"`
	Subnet      string    `json:"subnet"`
	NetworkSize int       `json:"networkSize"`
	State       string    `json:"state"`
	Problem     string    `json:"problem,omitempty"`
	Begun       time.Time `json:"begun"`
	Ended       time.Time `json:"ended,omitzero"`
}

// notes are the file, the newest at the end. Only the loop uses them.
type notes struct {
	file string
	all  []note
}

type notesFile struct {
	Version int    `json:"version"`
	Swarms  []note `json:"swarms"`
}

// loadNotes reads the file. One that is damaged is an error too: nobody knows then what was tried.
func loadNotes(dir string) (*notes, error) {
	n := &notes{file: filepath.Join(dir, "swarm.state")}
	raw, err := statefile.Read(n.file, maxNotes)
	if errors.Is(err, fs.ErrNotExist) {
		return n, nil
	}
	if err != nil {
		return nil, err
	}
	var doc notesFile
	if json.Unmarshal(raw, &doc) != nil || doc.Version != notesVersion || doc.Swarms == nil {
		return nil, errors.New(n.file + " is damaged, or of a newer agent")
	}
	n.all = doc.Swarms
	return n, nil
}

func (n *notes) has(id string) bool {
	return slices.ContainsFunc(n.all, func(one note) bool { return one.ID == id })
}

// last is the newest; false when there is none.
func (n *notes) last() (note, bool) {
	if len(n.all) == 0 {
		return note{}, false
	}
	return n.all[len(n.all)-1], true
}

// open is the one that has begun and has no result.
func (n *notes) open() (note, bool) {
	one, ok := n.last()
	return one, ok && one.State == control.SwarmRunning
}

// with is what the notes are with this one: in the place of the last, when it is the same swarm.
func (n *notes) with(one note) []note {
	next := slices.Clone(n.all)
	if last, ok := n.last(); ok && last.ID == one.ID {
		next = next[:len(next)-1]
	}
	next = append(next, one)
	return next[max(0, len(next)-notesKept):]
}

// write puts them on the disk. After an error they are as before.
func (n *notes) write(next []note) error {
	raw, err := json.Marshal(notesFile{notesVersion, next})
	if err == nil {
		err = statefile.Write(n.file, raw)
	}
	if err == nil {
		n.all = next
	}
	return err
}
