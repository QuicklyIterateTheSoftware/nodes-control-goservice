package mirror

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	notesVersion = 1
	maxNotes     = 1 << 20
)

// notes are what has to outlast this process. What runs is Docker's to say, by the names of the containers.
type notes struct {
	Version int    `json:"version"`
	Node    string `json:"node"`
	// Trial is the mirror that has taken the place of another one and has not served yet.
	Trial *trial `json:"trial"`
	// Failed is one that did not serve; the one before runs since Failed.Back.
	Failed *failed `json:"failed"`
	// Lost counts the failures in a row, since something served.
	Lost int `json:"lost"`
	// Served is the ID of the container whose parts were all ready once.
	Served string `json:"served"`
	// Resets are those that are done, ResetFailed the last one that was tried and is not.
	Resets      control.MirrorResets `json:"resets"`
	ResetFailed *resetFailed         `json:"resetFailed"`
	// Emptied is a reset whose part is empty, and which is not at its end.
	Emptied *emptied `json:"emptied"`
	// Short is why a reset has ended although the mirror did not serve, until it does.
	Short string `json:"short,omitempty"`
	// Networks are those of the mirror by their names, as they were when the mirror listened on them.
	Networks map[string]noted `json:"networks,omitempty"`
	// Past is whether this agent has led workspaces past the mirror last (routes.go).
	Past bool `json:"past,omitempty"`
	// Wait is the one for an idle moment.
	Wait *wait `json:"wait"`
}

// emptied is a part that was emptied at At for the reset Asked, with the containers for releases that still have what was in it before.
type emptied struct {
	Part   string    `json:"part"`
	Asked  int64     `json:"asked"`
	At     time.Time `json:"at"`
	Before []old     `json:"before"`
}

type old struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// wait is since when For waits for an idle moment. For names the image, the switch or the reset, so that no other one goes on with it.
type wait struct {
	For   string    `json:"for"`
	Since time.Time `json:"since"`
}

type resetFailed struct {
	For   string    `json:"for"`
	Times int       `json:"times"`
	Until time.Time `json:"until"`
	Why   string    `json:"why"`
}

type trial struct {
	Stamp string    `json:"stamp"`
	Image string    `json:"image"`
	Since time.Time `json:"since"`
}

type failed struct {
	Stamp string    `json:"stamp"`
	Image string    `json:"image"`
	Back  time.Time `json:"back"`
	Until time.Time `json:"until"`
	Why   string    `json:"why"`
}

func (l *Loop) notesFile() string { return filepath.Join(l.dir, "notes.json") }

// load reads the notes of a node. Those of another one do not count, and damaged ones are as none: a trial then has its whole time again.
func (l *Loop) load(node string) error {
	if l.notes != nil && l.notes.Node == node {
		return nil
	}
	raw, err := statefile.Read(l.notesFile(), maxNotes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	n := &notes{}
	if err != nil || json.Unmarshal(raw, n) != nil || n.Version != notesVersion || n.Node != node {
		n = &notes{Version: notesVersion, Node: node}
	}
	l.notes, l.filling, l.routed = n, filling{}, nil
	return nil
}

// waitsSince is since when that waits for an idle moment. It begins now when it did not before.
func (l *Loop) waitsSince(what string) (time.Time, error) {
	now := l.host.Now()
	if w := l.notes.Wait; w != nil && w.For == what && !w.Since.After(now) {
		return w.Since, nil
	}
	now = now.UTC().Round(0)
	return now, l.write(func(n *notes) { n.Wait = &wait{For: what, Since: now} })
}

// waitEnds is when nothing waits for an idle moment any more.
func (l *Loop) waitEnds() error {
	if l.notes.Wait == nil {
		return nil
	}
	return l.write(func(n *notes) { n.Wait = nil })
}

// write changes the notes. After an error they are as before.
func (l *Loop) write(change func(n *notes)) error {
	next := *l.notes
	change(&next)
	raw, err := json.Marshal(next)
	if err == nil {
		err = statefile.Write(l.notesFile(), raw)
	}
	if err == nil {
		l.notes = &next
	}
	return err
}
