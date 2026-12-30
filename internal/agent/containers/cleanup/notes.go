package cleanup

import (
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	notesVersion = 1
	maxNotes     = 16 << 20
	// removalsKept is how long a removal is noted.
	removalsKept = 30 * 24 * time.Hour
)

// removal is a CleanupRemoval with Docker's ID of the thing, by which the next try finds it.
type removal struct {
	control.CleanupRemoval
	Thing string `json:"thing"`
}

// notes are the content of the file: also the last report, so that a restart of the agent does not empty it.
type notes struct {
	Version int `json:"version"`
	// LookedAt is the last complete look, zero before the first.
	LookedAt time.Time `json:"lookedAt,omitzero"`
	// An agent from before a field of these leaves it out, and one that is put back must still be able to read the file: so the version stays.
	counters
	Found  []control.FoundThing `json:"found"`
	Others *control.OtherImages `json:"others"`
	// Removals have the newest first.
	Removals []removal `json:"removals"`
	// Networks are what Found and Removals have of networks, in the file only: an agent from before them, that was put back with its control service, would report them.
	Networks *networkNotes `json:"networks,omitempty"`
	// Run is the last run that somebody asked for, and Runs are the ids of the last ones, with that: none of them happens again.
	Run  *control.ReportedCleanupRun `json:"run,omitempty"`
	Runs []string                    `json:"runs,omitempty"`
	// Exact says that no counter has more than the time that was watched, and that Runs are all. An agent from before leaves it out: it could add up to mostCounted too much to what it first saw at
	// a removal, and may know nothing of runs.
	Exact bool `json:"exact"`
	// Lost says that Runs may lack some, as the file was lost, damaged or of such an agent. It ends with the first list that the control service has confirmed.
	Lost bool `json:"lost,omitempty"`
}

type networkNotes struct {
	Found    []control.FoundThing `json:"found"`
	Removals []removal            `json:"removals"`
}

// split puts the networks apart, for the file.
func (n notes) split() notes {
	of := networkNotes{}
	found, removals := []control.FoundThing{}, []removal{}
	for _, f := range n.Found {
		if f.Kind == control.CleanupNetwork {
			of.Found = append(of.Found, f)
		} else {
			found = append(found, f)
		}
	}
	for _, r := range n.Removals {
		if r.Kind == control.CleanupNetwork {
			of.Removals = append(of.Removals, r)
		} else {
			removals = append(removals, r)
		}
	}
	n.Found, n.Removals, n.Networks = found, removals, nil
	if len(of.Found)+len(of.Removals) > 0 {
		n.Networks = &of
	}
	return n
}

// joined is the other way round.
func (n notes) joined() notes {
	if of := n.Networks; of != nil {
		n.Found, n.Removals = slices.Concat(n.Found, of.Found), slices.Concat(n.Removals, of.Removals)
		slices.SortStableFunc(n.Removals, func(a, b removal) int { return b.At.Compare(a.At) })
		n.Networks = nil
	}
	return n
}

var errDamaged = errors.New("the notes are damaged, or of a newer agent")

func emptyNotes() notes {
	return notes{Version: notesVersion, Exact: true, Lost: true, counters: counters{Ours: map[string]bool{}, Unused: map[string]int64{}, Seen: map[string]int64{}}}
}

func notesFile(dir string) string { return filepath.Join(dir, "cleanup.state") }

// loadNotes reads the file. With errDamaged the notes are empty ones, and good to go on with: that only makes everything stay longer.
func loadNotes(dir string) (notes, error) {
	raw, err := statefile.Read(notesFile(dir), maxNotes)
	if errors.Is(err, fs.ErrNotExist) {
		return emptyNotes(), nil
	}
	if err != nil {
		return notes{}, err
	}
	n := notes{}
	err = json.Unmarshal(raw, &n)
	n = n.joined()
	if err != nil || n.Version != notesVersion || n.Ours == nil || n.Unused == nil || len(n.Removals) > control.MaxCleanupRemovals || len(n.Found) > control.MaxCleanupFound || n.Run != nil && len(n.Run.Things) > control.MaxCleanupFound {
		return emptyNotes(), errDamaged
	}
	for _, seconds := range n.Unused {
		if seconds < 0 || seconds > 1<<40 {
			return emptyNotes(), errDamaged
		}
	}
	for _, number := range n.Seen {
		if number < 1 || number > 1<<40 {
			return emptyNotes(), errDamaged
		}
	}
	if !n.Exact {
		n.Exact, n.Lost = true, true
		for k, seconds := range n.Unused {
			if n.Unused[k] = seconds - int64(mostCounted/time.Second); n.Unused[k] <= 0 {
				delete(n.Unused, k) // it begins with the next look
			}
		}
	}
	return n, nil
}

func (n notes) write(dir string, write func(path string, parts ...[]byte) error) error {
	raw, err := json.Marshal(n.split())
	if err != nil {
		return err
	}
	if len(raw) > maxNotes {
		return errors.New("the notes are too large")
	}
	return write(notesFile(dir), raw)
}

// failed is the last try of a thing that could not be removed.
func (n notes) failed(t thing) (removal, bool) {
	i := slices.IndexFunc(n.Removals, func(r removal) bool { return r.Kind == t.Kind && r.Thing == t.ID && r.Problem != nil })
	if i < 0 {
		return removal{}, false
	}
	return n.Removals[i], true
}

// with are the removals with one more: in the place of the failed tries of the same thing, with their id.
func (n notes) with(t thing, at time.Time, freed *int64, problem *string) []removal {
	one := removal{Thing: t.ID, CleanupRemoval: control.CleanupRemoval{ID: uuid.NewString(), Kind: t.Kind, Name: cut(t.Name, control.MaxCleanupName), At: at.UTC().Truncate(time.Second), FreedBytes: freed, Problem: problem}}
	before, again := n.failed(t)
	if again {
		one.ID = before.ID
	}
	next := []removal{one}
	for _, r := range n.Removals {
		if !again || r.ID != before.ID {
			next = append(next, r)
		}
	}
	return young(next, at)
}

// young leaves out what is too old, and what is too much.
func young(all []removal, now time.Time) []removal {
	all = slices.DeleteFunc(slices.Clone(all), func(r removal) bool { return now.Sub(r.At) > removalsKept })
	return all[:min(len(all), control.MaxCleanupRemovals)]
}

// report is what the control service is told.
func (n notes) report() control.ReportedCleanup {
	r := control.ReportedCleanup{Found: append([]control.FoundThing{}, n.Found...), Others: n.Others, Removals: []control.CleanupRemoval{}, Run: n.Run}
	if !n.LookedAt.IsZero() {
		at := n.LookedAt.UTC().Truncate(time.Second)
		r.LookedAt = &at
	}
	for _, one := range n.Removals {
		r.Removals = append(r.Removals, one.CleanupRemoval)
	}
	return r
}
